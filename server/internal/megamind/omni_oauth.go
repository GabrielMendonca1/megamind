package megamind

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

const (
	omniPRMPath           = "/.well-known/oauth-protected-resource"
	omniASPath            = "/.well-known/oauth-authorization-server"
	omniOAuthBodyLimit    = 16 << 10
	omniOAuthScope        = "megamind"
	omniOAuthPendingLimit = 200
)

var omniIssuerPath = regexp.MustCompile(`^(?:/[a-zA-Z0-9_~-][a-zA-Z0-9._~-]*)*$`)

type omniOAuthURLs struct{ issuer, issuerPath, resource, metadata, endpoints string }

func omniOAuthPublicURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#\\\"") ||
		u.RawPath != "" || !omniIssuerPath.MatchString(u.Path) || len(raw) > 1024 {
		return nil, errors.New("invalid OAuth public URL")
	}
	// HTTP is only for explicitly enabled local testing.
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && env("ALLOW_LOCAL_HTTP") == "true" &&
		(u.Hostname() == "localhost" || ip.IsLoopback())) {
		return nil, errors.New("invalid OAuth public URL scheme")
	}
	return u, nil
}

func omniOAuthEndpoints() (omniOAuthURLs, error) {
	u, err := omniOAuthPublicURL(env("PUBLIC_URL"))
	if err != nil {
		return omniOAuthURLs{}, err
	}
	origin := u.Scheme + "://" + u.Host
	mcp := companyAPIPrefix() + "/mcp"
	return omniOAuthURLs{u.String(), u.Path, origin + mcp, origin + omniPRMPath + mcp, origin + companyAPIPrefix() + "/oauth"}, nil
}

func registerOmniOAuth(se *core.ServeEvent, g *router.RouterGroup[*core.RequestEvent]) {
	o := &omniOAuth{}
	se.Router.GET(omniPRMPath, omniProtectedResource).Unbind(apis.DefaultActivityLoggerMiddlewareId)
	se.Router.GET(omniPRMPath+companyAPIPrefix()+"/mcp", omniProtectedResource).Unbind(apis.DefaultActivityLoggerMiddlewareId)
	se.Router.GET(omniASPath, omniAuthorizationServer).Unbind(apis.DefaultActivityLoggerMiddlewareId)
	se.Router.GET(omniASPath+"/{issuer...}", omniAuthorizationServer).Unbind(apis.DefaultActivityLoggerMiddlewareId)
	// PocketBase logs RequestURI (including the query) even on errors.
	oauth := g.Group("/oauth").Unbind(apis.DefaultActivityLoggerMiddlewareId)
	oauth.BindFunc(func(e *core.RequestEvent) error {
		if _, err := omniOAuthEndpoints(); err != nil {
			return omniOAuthError(e, 503, "temporarily_unavailable")
		}
		return e.Next()
	})
	oauth.POST("/register", o.register)
	oauth.GET("/authorize", o.authorizePage)
	oauth.POST("/authorize", o.authorize)
	oauth.POST("/token", o.token)
	se.App.Cron().MustAdd("omni-oauth-cleanup", "*/10 * * * *", func() {
		if err := omniOAuthCleanup(se.App); err != nil {
			se.App.Logger().Warn("omni OAuth cleanup failed", "error", err)
		}
	})
}

func omniProtectedResource(e *core.RequestEvent) error {
	u, err := omniOAuthEndpoints()
	if err != nil {
		return omniOAuthError(e, 503, "temporarily_unavailable")
	}
	return e.JSON(200, map[string]any{
		"resource": u.resource, "authorization_servers": []string{u.issuer},
		"bearer_methods_supported": []string{"header"}, "scopes_supported": []string{omniOAuthScope},
	})
}

func omniAuthorizationServer(e *core.RequestEvent) error {
	u, err := omniOAuthEndpoints()
	if err != nil {
		return omniOAuthError(e, 503, "temporarily_unavailable")
	}
	if path := e.Request.URL.Path; path != omniASPath && path != omniASPath+u.issuerPath {
		return omniOAuthError(e, 404, "not_found")
	}
	return e.JSON(200, map[string]any{
		"issuer": u.issuer, "authorization_endpoint": u.endpoints + "/authorize",
		"token_endpoint": u.endpoints + "/token", "registration_endpoint": u.endpoints + "/register",
		"scopes_supported":         []string{omniOAuthScope},
		"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported": []string{"none"}, "code_challenge_methods_supported": []string{"S256"},
	})
}

func omniOAuthChallenge(e *core.RequestEvent) {
	if u, err := omniOAuthEndpoints(); err == nil {
		e.Response.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+u.metadata+`"`)
	}
}

type omniOAuth struct{ rate omniRateBucket }

func omniOAuthError(e *core.RequestEvent, status int, code string) error {
	return e.JSON(status, map[string]string{"error": code})
}

func omniOAuthSecret() string {
	var b [32]byte
	rand.Read(b[:]) // crypto/rand.Read either fills b or terminates the process.
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func omniOAuthValidSecret(s string) bool {
	if len(s) != 43 {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil && len(b) == 32
}

func omniOAuthVisible(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

func omniOAuthRedirectAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "#\\") ||
		!omniOAuthVisible(raw) || !strings.HasPrefix(raw, u.Scheme+"://") {
		return false
	}
	// Don't register a callback that already contains protocol response keys.
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || q.Has("code") || q.Has("state") || q.Has("error") {
		return false
	}
	loopback := u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1")
	if u.Scheme != "https" && !loopback {
		return false
	}
	allowlist := env("OAUTH_REDIRECT_ALLOWLIST")
	if allowlist == "" {
		allowlist = "https://claude.ai/api/mcp/auth_callback,https://claude.com/api/mcp/auth_callback"
	}
	for entry := range strings.SplitSeq(allowlist, ",") {
		entry = strings.TrimSpace(entry)
		if entry == raw {
			return true
		}
		if loopback && entry == "http://"+u.Hostname()+":*" {
			port, err := strconv.ParseUint(u.Port(), 10, 16)
			if err == nil && port != 0 {
				return true
			}
		}
	}
	return false
}

func omniOAuthMedia(e *core.RequestEvent, want string) bool {
	media, _, err := mime.ParseMediaType(e.Request.Header.Get("Content-Type"))
	return err == nil && media == want
}

func (o *omniOAuth) register(e *core.RequestEvent) error {
	if !o.rate.rate(e, []string{"register:" + omniIP(e)}, []int{20}) {
		return omniOAuthError(e, 429, "temporarily_unavailable")
	}
	if !omniOAuthMedia(e, "application/json") {
		return omniOAuthError(e, 400, "invalid_client_metadata")
	}
	var input struct {
		Name       string   `json:"client_name"`
		Redirects  []string `json:"redirect_uris"`
		AuthMethod *string  `json:"token_endpoint_auth_method"`
		Grants     []string `json:"grant_types"`
		Responses  []string `json:"response_types"`
	}
	d := json.NewDecoder(http.MaxBytesReader(e.Response, e.Request.Body, omniOAuthBodyLimit))
	if d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF ||
		(input.AuthMethod != nil && *input.AuthMethod != "none") ||
		(input.Responses != nil && !slices.Equal(input.Responses, []string{"code"})) || len(input.Redirects) > 8 {
		return omniOAuthError(e, 400, "invalid_client_metadata")
	}
	if len(input.Redirects) == 0 || slices.ContainsFunc(input.Redirects, func(uri string) bool { return !omniOAuthRedirectAllowed(uri) }) {
		return omniOAuthError(e, 400, "invalid_redirect_uri")
	}
	if input.Grants == nil {
		input.Grants = []string{"authorization_code"}
	}
	if !slices.Contains(input.Grants, "authorization_code") || len(input.Grants) > 2 ||
		(len(input.Grants) == 2 && !slices.Contains(input.Grants, "refresh_token")) {
		return omniOAuthError(e, 400, "invalid_client_metadata")
	}
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" {
		input.Name = "MCP client"
	}
	if !omniOAuthVisible(input.Name) || utf8.RuneCountInString(input.Name) > 60 {
		return omniOAuthError(e, 400, "invalid_client_metadata")
	}
	id := omniOAuthSecret()
	err := e.App.RunInTransaction(func(tx core.App) error {
		col, err := tx.FindCollectionByNameOrId("mm_oauth_clients")
		if err != nil {
			return err
		}
		now := time.Now()
		if err := omniOAuthMakePendingRoom(tx, now); err != nil {
			return err
		}
		client := core.NewRecord(col)
		client.Set("client_id", id)
		client.Set("client_name", input.Name)
		client.Set("redirect_uris", input.Redirects)
		client.Set("allow_refresh", slices.Contains(input.Grants, "refresh_token"))
		client.Set("registered_at", now)
		client.Set("last_used_at", now)
		return tx.Save(client)
	})
	if err != nil {
		return omniOAuthError(e, 500, "server_error")
	}
	return e.JSON(201, map[string]any{"client_id": id, "client_name": input.Name,
		"redirect_uris": input.Redirects, "token_endpoint_auth_method": "none", "response_types": []string{"code"}, "grant_types": input.Grants})
}

func omniOAuthClient(app core.App, id string) (*core.Record, error) {
	if !omniOAuthValidSecret(id) {
		return nil, errOmniOAuthGrant
	}
	return app.FindFirstRecordByFilter("mm_oauth_clients", "client_id = {:id}", dbx.Params{"id": id})
}

func omniOAuthParams(q url.Values) bool {
	for _, values := range q {
		if len(values) != 1 || len(values[0]) > 2048 || !omniOAuthVisible(values[0]) {
			return false
		}
	}
	return true
}

func omniOAuthForm(e *core.RequestEvent) (url.Values, bool) {
	if !omniOAuthMedia(e, "application/x-www-form-urlencoded") {
		return nil, false
	}
	e.Request.Body = http.MaxBytesReader(e.Response, e.Request.Body, omniOAuthBodyLimit)
	err := e.Request.ParseForm()
	return e.Request.PostForm, err == nil && omniOAuthParams(e.Request.PostForm)
}

func omniOAuthResourceMatches(q url.Values, resource string) bool {
	return !q.Has("resource") || q.Get("resource") == resource
}
