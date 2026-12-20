//go:build testing

package megamind_test

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	_ "github.com/henrygd/beszel/internal/migrations"
	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

type omniTestAPI struct {
	app   *beszelTests.TestHub
	mux   http.Handler
	user  *core.Record
	token string
}

func newOmniTestAPI(t *testing.T) *omniTestAPI {
	t.Helper()
	t.Setenv("APP_URL", "https://mainframe.example")
	t.Setenv("OMNI_ALLOW_LOCAL_HTTP", "")
	t.Setenv("OMNI_TRUSTED_PROXY_CIDRS", "")
	// No GitHub read token by default: a token in the developer's environment
	// must never make the project-context pass talk to the real GitHub.
	t.Setenv("OMNI_GITHUB_TOKEN", "")
	// The context pass runs inline in tests: assertions see its writes and no
	// goroutine writes to the test app after it is torn down.
	t.Cleanup(megamind.OmniSetContextPassSyncForTest(true))
	t.Cleanup(megamind.OmniSetOrgSyncSyncForTest(true))
	app, err := beszelTests.NewTestHub(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(app.Cleanup)
	_ = app.StartHub() // TestApp registers hooks but deliberately cannot start a live server.
	router, err := apis.NewRouter(app)
	require.NoError(t, err)
	event := &core.ServeEvent{App: app, Router: router, Server: &http.Server{}}
	require.NoError(t, app.OnServe().Trigger(event, func(e *core.ServeEvent) error {
		mux, err := e.Router.BuildMux()
		if err != nil {
			return err
		}
		e.Server.Handler = mux
		return nil
	}))
	mux := event.Server.Handler
	user, err := beszelTests.CreateUserWithRole(app, "omni-user@example.com", "password123", "user")
	require.NoError(t, err)
	token, err := user.NewAuthToken()
	require.NoError(t, err)
	return &omniTestAPI{app: app, mux: mux, user: user, token: token}
}
func (a *omniTestAPI) request(method, path, token string, body any) *httptest.ResponseRecorder {
	var reader io.Reader
	if raw, ok := body.(string); ok {
		reader = strings.NewReader(raw)
	} else if body != nil {
		b, _ := json.Marshal(body)
		reader = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, "https://mainframe.example"+path, reader)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// Untrusted principal headers must never influence authorization.
	req.Header.Set("X-Omni-Principal", "spoofed")
	req.Header.Set("X-Client-Secret", "do-not-forward")
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	return rec
}
func omniJSON(t *testing.T, r *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	require.Equal(t, status, r.Code, r.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &body))
	return body
}
func omniHashTest(s string) string { b := sha256.Sum256([]byte(s)); return hex.EncodeToString(b[:]) }
func omniSecretTest(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString(b)
}
func (a *omniTestAPI) startEnrollment(t *testing.T) (string, map[string]any) {
	t.Helper()
	return a.startEnrollmentLabeled(t, "Engineering laptop")
}
func (a *omniTestAPI) startEnrollmentLabeled(t *testing.T, label string) (string, map[string]any) {
	t.Helper()
	token := omniSecretTest(t)
	res := omniJSON(t, a.request("POST", "/api/omni/devices/enrollments", "", map[string]any{"label": label, "credential_hash": omniHashTest(token)}), 200)
	return token, res
}
func (a *omniTestAPI) enroll(t *testing.T) (string, string) {
	t.Helper()
	return a.enrollLabeled(t, "Engineering laptop")
}

// enrollLabeled approves a second device credential for the same PB user.
func (a *omniTestAPI) enrollLabeled(t *testing.T, label string) (string, string) {
	t.Helper()
	token, start := a.startEnrollmentLabeled(t, label)
	approval := omniJSON(t, a.request("POST", "/api/omni/devices/enrollments/approve", a.token, map[string]any{"user_code": start["user_code"], "confirm": true}), 200)
	return token, approval["device_id"].(string)
}

// tool calls one MCP tool and returns its decoded payload, failing the test if
// the call answered an error envelope. A catalog tool is called the way mm
// calls it: the caller session (session_id or from_session in args) and the
// idempotency key (request_id) travel in _meta, and the answer is the whole
// payload (X-Megamind-Format: full).
func (a *omniTestAPI) tool(t *testing.T, token, name string, args map[string]any) map[string]any {
	t.Helper()
	response := omniJSON(t, a.mcpCall(token, name, args), 200)
	result := response["result"].(map[string]any)
	require.NotContains(t, result, "isError", result)
	return omniToolPayload(t, response)
}

// omniFlatSessions lists every session of a list_sessions payload.
func omniFlatSessions(payload map[string]any) []any {
	out := []any{}
	people, _ := payload["people"].([]any)
	for _, raw := range people {
		sessions, _ := raw.(map[string]any)["sessions"].([]any)
		out = append(out, sessions...)
	}
	return out
}

// register says hello for a session and returns its presence record.
func (a *omniTestAPI) register(t *testing.T, token string, args map[string]any) map[string]any {
	t.Helper()
	return a.tool(t, token, "hello", args)["session"].(map[string]any)
}

// toolError calls one MCP tool and returns the contract error code.
func (a *omniTestAPI) toolError(t *testing.T, token, name string, args map[string]any) string {
	t.Helper()
	return a.toolFailure(t, token, name, args)["code"].(string)
}

func (a *omniTestAPI) toolFailure(t *testing.T, token, name string, args map[string]any) map[string]any {
	t.Helper()
	response := omniJSON(t, a.mcpCall(token, name, args), 200)
	require.Equal(t, true, response["result"].(map[string]any)["isError"], response)
	return omniToolPayload(t, response)["error"].(map[string]any)
}

// mcpCall posts one tools/call; see tool.
func (a *omniTestAPI) mcpCall(token, name string, args map[string]any) *httptest.ResponseRecorder {
	if !megamind.OmniCatalogTool(name) {
		return a.request("POST", "/api/omni/mcp", token, omniCall(name, args))
	}
	public, meta := map[string]any{}, map[string]any{}
	for k, v := range args {
		switch k {
		case "session_id", "from_session":
			meta["megamind/session_id"] = v
		case "request_id":
			meta["megamind/request_id"] = v
		default:
			public[k] = v
		}
	}
	b, _ := json.Marshal(omniRPCBody("tools/call", map[string]any{"name": name, "arguments": public, "_meta": meta}))
	req := httptest.NewRequest("POST", "https://mainframe.example/api/omni/mcp", bytes.NewReader(b))
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Megamind-Format", "full")
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	return rec
}

func omniRPCBody(method string, params any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": 7, "method": method, "params": params}
}
func omniCall(name string, args map[string]any) map[string]any {
	return omniRPCBody("tools/call", map[string]any{"name": name, "arguments": args})
}
func omniToolPayload(t *testing.T, response map[string]any) map[string]any {
	t.Helper()
	result := response["result"].(map[string]any)
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &payload))
	return payload
}

// omniSessionOf finds the session of a person in a chat_members payload.
func omniMemberSession(t *testing.T, payload map[string]any, handle, sessionID string) map[string]any {
	t.Helper()
	for _, raw := range payload["people"].([]any) {
		member := raw.(map[string]any)
		if member["handle"] != handle {
			continue
		}
		for _, rawSession := range member["sessions"].([]any) {
			session := rawSession.(map[string]any)
			if session["session_id"] == sessionID {
				return session
			}
		}
	}
	require.FailNowf(t, "session not listed", "handle %q session %q in %v", handle, sessionID, payload)
	return nil
}

// guardedTool calls one tool as the ARCA MCP proxy does for Claude Code and
// Codex: same device bearer plus the v7 runtime guard header.
func (a *omniTestAPI) guardedTool(t *testing.T, token, name string, args map[string]any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(omniCall(name, args))
	req := httptest.NewRequest("POST", "https://mainframe.example/api/omni/mcp", bytes.NewReader(b))
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Megamind-Runtime-Guard", "v7")
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	return omniJSON(t, rec, 200)
}

func omniHistoryTestFind(t *testing.T, payload map[string]any, id, kind string) map[string]any {
	t.Helper()
	for _, raw := range payload["items"].([]any) {
		item := raw.(map[string]any)
		if item["id"] == id && item["kind"] == kind {
			return item
		}
	}
	t.Fatalf("%s %s missing: %v", kind, id, payload)
	return nil
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return string(raw)
}
