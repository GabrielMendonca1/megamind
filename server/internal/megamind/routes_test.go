//go:build testing

package megamind_test

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// routeGroups are the prefixes of the routes registered on a group, by file.
var routeGroups = map[string]string{"person_chat.go": "/person", "person_spaces.go": "/person", "omni_oauth.go": "/oauth"}

// openRoutes answer somebody who proved nothing, and why.
var openRoutes = map[string]string{
	"GET /health":                         "says that the server lives",
	"POST /devices/enrollments":           "a computer starts signing in",
	"POST /devices/enrollments/{id}/poll": "proved by the secret of the sign-in",
	"GET /devices/ssh-ca":                 "a public key",
	"POST /github/webhook":                "proved by GitHub's signature",
	"POST /oauth/register":                "a connector starts signing in",
	"GET /oauth/authorize":                "a page that asks to sign in",
	"POST /oauth/token":                   "proved by the code",
	"GET /mcp":                            "answers nothing: there is no stream",
	"POST /devices/self/revoke":           "whoever has a credential may end it, also after leaving",
}

// connectorRoutes are what the token of a connector (OAuth) is for: MCP, and
// the list of what its own person let it do.
var connectorRoutes = map[string]bool{"POST /mcp": true, "GET /me/operator-grants": true, "GET /me/operator-audit": true}

// allRoutes are the routes of the company API, "METHOD /path", read from the
// syntax: a route added tomorrow is in it.
func allRoutes(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	methods := []string{"GET", "POST", "PUT", "PATCH", "DELETE"}
	var out []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "omni_desktop_updates.go" { // its own group, with its own key
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 {
				return true
			}
			fn, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !slices.Contains(methods, fn.Sel.Name) {
				return true
			}
			path, ok := call.Args[0].(*ast.BasicLit)
			if !ok {
				return true
			}
			value, err := strconv.Unquote(path.Value)
			require.NoError(t, err)
			out = append(out, fn.Sel.Name+" "+routeGroups[name]+value)
			return true
		})
	}
	for _, action := range []string{"inspect", "approve", "deny"} { // registered in a loop
		out = append(out, "POST /devices/enrollments/"+action)
	}
	require.Greater(t, len(out), 60)
	seen := map[string]bool{}
	for _, route := range out {
		require.False(t, seen[route], "%s is registered twice: the server does not start", route)
		seen[route] = true
	}
	return out
}

type readBody struct {
	io.Reader
	read bool
}

func (b *readBody) Read(p []byte) (int, error) { b.read = true; return b.Reader.Read(p) }

// Every route refuses whoever has no business there, before it reads what they
// sent: nobody, a wrong credential, a connector (whose token is for MCP alone),
// and who left the company, by computer or by browser.
func TestEveryRouteRefusesStrangers(t *testing.T) {
	param := regexp.MustCompile(`\{[^}]+\}`)
	routes := allRoutes(t)
	for route := range openRoutes {
		require.Contains(t, routes, route, "gone: take it off the list")
	}
	t.Setenv("MEGAMIND_OPS_V1", "1")
	t.Setenv("OMNI_OWNERS_SYNC_TOKEN", "the-key-of-the-machines")
	a := newOmniTestAPI(t)
	client, approve, _ := operatorConsent(t, a)
	connector := operatorRedeem(t, a, client, approve(a.token, "open"))
	gone, goneBrowser, goneDevice := omniChatPartner(t, a, "gone@example.com", "gone", "Gone laptop")
	setMember(t, a, gone, "creator", false)
	strangers := map[string]string{"nobody": "", "a wrong credential": omniSecretTest(t), "a connector": connector,
		"the computer of who left": goneDevice, "the browser of who left": goneBrowser}
	for _, route := range routes {
		if openRoutes[route] != "" {
			continue
		}
		method, path, _ := strings.Cut(route, " ")
		path = param.ReplaceAllString(path, "abcdefghij12345")
		for who, credential := range strangers {
			if who == "a connector" && connectorRoutes[route] {
				continue
			}
			for _, kind := range []string{"application/json", "multipart/form-data; boundary=x"} {
				body := &readBody{Reader: strings.NewReader(`{"id":1}`)}
				// A stream that lets somebody in ends here, not at the end of the test.
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				req := httptest.NewRequestWithContext(ctx, method, "https://mainframe.example/api/omni"+path, body)
				req.RemoteAddr = "192.0.2.77:1234"
				req.Header.Set("Content-Type", kind)
				if credential != "" {
					req.Header.Set("Authorization", "Bearer "+credential)
				}
				rec := httptest.NewRecorder()
				a.mux.ServeHTTP(rec, req)
				cancel()
				assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, rec.Code, "%s let %s in: %s", route, who, rec.Body.String())
				assert.False(t, body.read, "%s read the body of %s", route, who)
			}
		}
	}
}

// The browser reaches no table: every rule that writes is closed, and one that
// reads names the person who asks.
func TestTablesAreClosed(t *testing.T) {
	a := newOmniTestAPI(t)
	collections, err := a.app.FindAllCollections()
	require.NoError(t, err)
	require.NotEmpty(t, collections)
	// Rows with a person in them that others may read, and why.
	shared := map[string]string{
		"mm_org_access":   "its rule is for admins",
		"mm_time_entries": "hours of a project, for the whole company; and no route gives out the sign-in the rule asks for",
	}
	for _, c := range collections {
		if c.System {
			continue // PocketBase's own
		}
		for name, rule := range map[string]*string{"create": c.CreateRule, "update": c.UpdateRule, "delete": c.DeleteRule} {
			assert.Nil(t, rule, "%s: anyone the %s rule allows writes without the server's checks", c.Name, name)
		}
		for name, rule := range map[string]*string{"list": c.ListRule, "view": c.ViewRule} {
			if rule != nil {
				assert.Contains(t, *rule, "@request.auth.", "%s: the %s rule asks nothing of who reads", c.Name, name)
				// A row that is somebody's is read by that person only.
				for _, field := range []string{"owner", "actor", "person", "user", "from_person", "to_person"} {
					if c.Fields.GetByName(field) != nil && shared[c.Name] == "" {
						assert.Contains(t, *rule, field+" = @request.auth.id", "%s: the %s rule shows rows of other people", c.Name, name)
						assert.NotContains(t, *rule, "||", "%s: the %s rule has another way in", c.Name, name)
					}
				}
			}
		}
	}
}
