//go:build testing

package megamind_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/henrygd/beszel/internal/megamind"
	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// GitHub organization access, ported without can (removed) and without
// approvals (removed): the sync of roles and repos, its failure modes, and
// what list_sessions shows of it; an ask to a maintainer is a tracked request.
// (TestOmniOrgAccess)
func TestPortedOrgAccess(t *testing.T) {
	a := newOmniTestAPI(t)
	t.Setenv("MEGAMIND_GITHUB_ORG", "omni-ogtech")
	t.Setenv("MEGAMIND_GITHUB_TOKEN", "fake-token")
	token, _ := a.enroll(t)
	partner, _, _ := omniChatPartner(t, a, "maintainer@example.com", "maintainer", "Maintainer laptop")
	orgMember, _, _ := omniChatPartner(t, a, "member@example.com", "member", "Member laptop")
	orgMember.Set("github_login", "Member")
	require.NoError(t, a.app.Save(orgMember))
	a.user.Set("github_login", "Founder")
	partner.Set("github_login", "Maintainer")
	require.NoError(t, a.app.Save(a.user))
	require.NoError(t, a.app.Save(partner))
	col, err := a.app.FindCollectionByNameOrId("mm_projects")
	require.NoError(t, err)
	project := core.NewRecord(col)
	project.Set("key", "mainframe")
	project.Set("title", "Mainframe")
	project.Set("status", "active")
	project.Set("synced_at", time.Now())
	project.Set("repos", []string{"github.com/omni-ogtech/mainframe", "github.com/omni-ogtech/second", "github.com/elsewhere/ignored"})
	require.NoError(t, a.app.Save(project))
	var calls atomic.Int32
	var forbidden, paginate, membersForbidden atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		require.Equal(t, "Bearer fake-token", r.Header.Get("Authorization"))
		require.Equal(t, "2022-11-28", r.Header.Get("X-GitHub-Api-Version"))
		require.Equal(t, "application/vnd.github+json", r.Header.Get("Accept"))
		require.Equal(t, "100", r.URL.Query().Get("per_page"))
		if forbidden.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/orgs/omni-ogtech/members":
			role := r.URL.Query().Get("role")
			require.Contains(t, []string{"", "admin"}, role)
			if role == "" && membersForbidden.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if paginate.Load() && r.URL.Query().Get("page") == "" {
				w.Header().Set("Link", `<?role=`+role+`&per_page=100&page=2>; rel="next"`)
				fmt.Fprint(w, `[]`)
			} else if role == "admin" {
				fmt.Fprint(w, `[{"login":"founder"}]`)
			} else {
				fmt.Fprint(w, `[{"login":"FOUNDER"},{"login":"MEMBER"}]`)
			}
		case "/repos/omni-ogtech/mainframe/collaborators", "/repos/omni-ogtech/second/collaborators":
			require.Equal(t, "all", r.URL.Query().Get("affiliation"))
			fmt.Fprint(w, `[{"login":"founder","role_name":"admin"},{"login":"maintainer","role_name":"maintain"}]`)
		default:
			t.Errorf("unexpected request: %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	defer megamind.OmniSetGitHubAPIForTest(server.URL)()
	megamind.OmniRunOrgSyncForTest(a.app)
	require.Equal(t, int32(4), calls.Load())
	ownerAccess := omniAccessRecord(t, a, a.user)
	require.Equal(t, "owner", ownerAccess.GetString("org_role"))
	require.Equal(t, "none", omniAccessRecord(t, a, partner).GetString("org_role"))
	memberAccess := omniAccessRecord(t, a, orgMember)
	require.Equal(t, "member", memberAccess.GetString("org_role"))
	var memberRepos map[string]string
	require.NoError(t, memberAccess.UnmarshalJSONField("repos", &memberRepos))
	require.Empty(t, memberRepos)
	var externalRepos map[string]string
	require.NoError(t, omniAccessRecord(t, a, partner).UnmarshalJSONField("repos", &externalRepos))
	require.Equal(t, "maintain", externalRepos["github.com/omni-ogtech/mainframe"])
	var repos map[string]string
	require.NoError(t, ownerAccess.UnmarshalJSONField("repos", &repos))
	require.Len(t, repos, 2)
	require.Empty(t, ownerAccess.GetString("error"))
	require.False(t, ownerAccess.GetDateTime("synced_at").IsZero())

	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Organization authority"})
	// An ask to a maintainer is a tracked request (no approval shape).
	sent := a.send(t, token, sessionOne, map[string]any{"to": "@maintainer", "body": "Posso fazer push?", "ask": true, "request_id": omniUUIDn(101)})
	request, err := megamind.LegacyRecordForTest(a.app, "mm_requests", sent["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "sent", request.GetString("status"))
	who := a.tool(t, token, "list_sessions", map[string]any{"session_id": sessionOne, "project": "mainframe"})
	require.Equal(t, "owner", omniPersonByHandle(t, who, "omni-user")["org_role"])
	require.Equal(t, []any{"@maintainer", "@omni-user"}, who["maintainers"])
	require.Equal(t, "omni-ogtech", who["org"])

	// A failed sync keeps the last good state and says why.
	forbidden.Store(true)
	before := omniAccessRecord(t, a, a.user)
	megamind.OmniRunOrgSyncForTest(a.app)
	failed := omniAccessRecord(t, a, a.user)
	require.Equal(t, before.GetString("repos"), failed.GetString("repos"))
	require.Equal(t, before.GetString("synced_at"), failed.GetString("synced_at"))
	require.Equal(t, before.GetString("org_role"), failed.GetString("org_role"))
	require.Contains(t, failed.GetString("error"), "403")
	who = a.tool(t, token, "list_sessions", map[string]any{"session_id": sessionOne, "project": "mainframe"})
	require.Contains(t, who["org_sync_error"], "403")
	// No token: no call, the cached state is untouched.
	t.Setenv("MEGAMIND_GITHUB_TOKEN", "")
	count := calls.Load()
	megamind.OmniRunOrgSyncForTest(a.app)
	require.Equal(t, count, calls.Load())
	failed = omniAccessRecord(t, a, a.user)
	require.Equal(t, before.GetString("repos"), failed.GetString("repos"))
	require.Contains(t, failed.GetString("error"), "403")
	// Paginated members are followed.
	t.Setenv("MEGAMIND_GITHUB_TOKEN", "fake-token")
	forbidden.Store(false)
	paginate.Store(true)
	calls.Store(0)
	megamind.OmniRunOrgSyncForTest(a.app)
	require.Equal(t, int32(6), calls.Load())
	require.Equal(t, "member", omniAccessRecord(t, a, orgMember).GetString("org_role"))
	membersForbidden.Store(true)
	megamind.OmniRunOrgSyncForTest(a.app)
	require.Contains(t, omniAccessRecord(t, a, a.user).GetString("error"), "403")
	membersForbidden.Store(false)
	// No GitHub login: unknown, and why.
	a.user.Set("github_login", "")
	require.NoError(t, a.app.Save(a.user))
	megamind.OmniRunOrgSyncForTest(a.app)
	missing := omniAccessRecord(t, a, a.user)
	require.Equal(t, "unknown", missing.GetString("org_role"))
	require.Contains(t, missing.GetString("error"), "github_login")
	repos = nil
	require.NoError(t, missing.UnmarshalJSONField("repos", &repos))
	require.Empty(t, repos)
}

// A lookup miss names what was looked up (lookup, tenant, value) without
// echoing it in the message, for every address form and every tool that
// takes one. (TestOmniLookupMisses)
func TestPortedLookupMisses(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, revokedID := a.enrollLabeled(t, "Revoked workstation")
	revoked, err := a.app.FindRecordById("mm_devices", revokedID)
	require.NoError(t, err)
	revoked.Set("revoked_at", time.Now())
	require.NoError(t, a.app.Save(revoked))
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	hidden := omniChatUser(t, a, "hidden@example.com", "hidden")
	hidden.Set("role", "")
	require.NoError(t, a.app.SaveNoValidate(hidden))
	check := func(t *testing.T, failure map[string]any, lookup, tenant, value string) {
		t.Helper()
		require.Equal(t, "not_found", failure["code"])
		require.NotContains(t, failure["message"], value)
		require.Equal(t, map[string]any{"lookup": lookup, "tenant": tenant, "value": value}, failure["detail"])
	}
	for i, tc := range []struct{ name, input, lookup, value string }{
		{"group", "#Elsewhere", "group", "#Elsewhere"},
		{"missing actor", "actor:pb:abcdefghijklmno", "actor", "actor:pb:abcdefghijklmno"},
		{"unavailable actor", "actor:pb:" + hidden.Id, "actor", "actor:pb:" + hidden.Id},
		{"missing device", "device:abcdefghijklmno", "device", "device:abcdefghijklmno"},
		{"revoked device", "device:" + revokedID, "device", "device:" + revokedID},
		{"session ID", omniUUIDn(45), "session", omniUUIDn(45)},
		{"session prefix", "  FFFFFF  ", "session", "FFFFFF"},
		{"session label", "  Unknown label  ", "session", "Unknown label"},
		{"reserved handle", "@Omni", "handle", "@Omni"},
		{"unavailable handle", "@HiDden", "handle", "@HiDden"},
		{"missing handle", "  @Nobody  ", "handle", "@Nobody"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := a.toolFailure(t, token, "send_message", map[string]any{"session_id": sessionOne, "to": tc.input, "body": "Hi", "request_id": omniUUIDn(60 + i)})
			check(t, failure, tc.lookup, "omni", tc.value)
		})
	}
	for _, tc := range []struct{ lookup, value string }{
		{"session", omniUUIDn(45)},
		{"device", "device:abcdefghijklmno"},
		{"device", "device:" + revokedID},
		{"actor", "actor:pb:abcdefghijklmno"},
		{"actor", "actor:pb:" + hidden.Id},
	} {
		t.Run("delegate_task/"+tc.value, func(t *testing.T) {
			check(t, a.toolFailure(t, token, "delegate_task", map[string]any{"session_id": sessionOne, "to": tc.value, "title": "New request", "body": "Hi", "request_id": omniUUIDn(80)}), tc.lookup, "omni", tc.value)
		})
	}
	missingSession := omniUUIDn(46)
	check(t, a.toolFailure(t, token, "read_inbox", map[string]any{"session_id": missingSession}), "caller_session", "omni", missingSession)
	missingRequest := "abcdefghijklmno"
	check(t, a.toolFailure(t, token, "reply_request", map[string]any{"session_id": sessionOne, "id": missingRequest, "status": "accepted"}), "request", "omni", missingRequest)
	// HTTP path parameters can exceed the tool argument length limit.
	t.Setenv("MEGAMIND_TENANT", "arca")
	arca := newOmniTestAPI(t)
	prefix := strings.Repeat("é", 120)
	// Sanitize before trimming and truncating, with no echo in the message.
	input := url.PathEscape("\u200b  \x1b\n\u202e\u2066\u200d\ufe0f" + prefix + "extra  \u2069")
	failure := omniJSON(t, arca.request("POST", "/api/arca/me/requests/"+input+"/reply", arca.token, map[string]any{"status": "done"}), 404)["error"].(map[string]any)
	check(t, failure, "request", "arca", prefix)
	require.Equal(t, "No request with this id in this Mainframe.", failure["message"])
}

// The hub MCP endpoint: device credentials only, JSON-RPC checked, unknown
// methods and removed tools refused, unknown arguments refused before any
// record is touched, the Brain-era REST gone, the body limited, and a
// device of an owner without a usable role refused.
// (TestOmniGatewayAuthenticationAndAllowlist; its listing assertions are
// TestMCPToolMatrix's now)
func TestPortedGatewayAuthentication(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	omniJSON(t, a.request("POST", "/api/omni/mcp", a.token, omniRPCBody("ping", nil)), 401)
	omniJSON(t, a.request("POST", "/api/omni/mcp", "", omniRPCBody("ping", nil)), 401)
	omniJSON(t, a.request("GET", "/api/omni/events", a.token, nil), 401)
	super, err := beszelTests.CreateSuperuser(a.app, "omni-super@example.com", "password123")
	require.NoError(t, err)
	superToken, err := super.NewAuthToken()
	require.NoError(t, err)
	omniJSON(t, a.request("POST", "/api/omni/mcp", superToken, omniRPCBody("ping", nil)), 401)
	for _, body := range []string{`[]`, `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, `{"jsonrpc":"1.0","id":1,"method":"ping"}`, `{"jsonrpc":"2.0","id":{},"method":"ping"}`} {
		result := omniJSON(t, a.request("POST", "/api/omni/mcp", token, body), 200)
		require.Equal(t, float64(-32600), result["error"].(map[string]any)["code"])
	}
	result := omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("resources/read", map[string]any{})), 200)
	require.Equal(t, float64(-32602), result["error"].(map[string]any)["code"])
	result = omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("prompts/list", map[string]any{})), 200)
	require.Equal(t, float64(-32601), result["error"].(map[string]any)["code"])
	for _, tool := range []string{"project_get", "project_put", "tasks_list", "task_get", "task_put", "task_create", "activity_list", "repo_report", "repos_list", "repos_unlinked", "write", "can", "approval_request", "fetch", "space_create"} {
		result = omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniCall(tool, map[string]any{"id": "abc"})), 200)
		require.Equal(t, float64(-32602), result["error"].(map[string]any)["code"], tool)
	}
	before := a.rows(t)
	require.Equal(t, "invalid_request", a.toolError(t, token, "list_projects", map[string]any{"principal": map[string]any{"role": "admin"}}))
	require.Equal(t, before, a.rows(t))
	t.Setenv("MEGAMIND_PROJECTS_V1", "0")
	for _, method := range []string{"GET", "POST"} {
		body := omniJSON(t, a.request(method, "/api/omni/projects", a.token, nil), 501)
		require.Equal(t, "MEGAMIND_PROJECTS_V1", body["flag"])
	}
	require.Equal(t, 404, a.request("PUT", "/api/omni/projects", a.token, nil).Code)
	for _, path := range []string{"/api/omni/projects/one", "/api/omni/tasks", "/api/omni/activity", "/api/omni/agents", "/api/omni/repos", "/api/omni/repos/unlinked"} {
		require.Equal(t, 404, a.request("PUT", path, a.token, map[string]any{"title": "x"}).Code, path)
		require.Equal(t, 404, a.request("POST", path, a.token, map[string]any{"title": "x"}).Code, path)
		require.NotContains(t, a.request("GET", path, a.token, nil).Body.String(), "items", path)
	}
	init := omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("initialize", map[string]any{"protocolVersion": "2025-03-26"})), 200)
	require.Equal(t, "2025-03-26", init["result"].(map[string]any)["protocolVersion"])
	require.Contains(t, init["result"].(map[string]any)["capabilities"], "resources")
	require.Equal(t, 202, a.request("POST", "/api/omni/mcp", token, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}).Code)
	omniJSON(t, a.request("POST", "/api/omni/mcp", token, strings.Repeat(" ", 513<<10)+`{}`), 400)
	a.user.Set("role", "unknown")
	require.NoError(t, a.app.SaveNoValidate(a.user))
	omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("ping", map[string]any{})), 403)
}

// The owner grant (the Duet as its owner): without it the client cannot
// write to the owner's sessions nor open one; with it, its message reaches
// the owner's session as the owner's own (owner_oauth, via oauth), it opens
// sessions with a first prompt, reads and closes them; another client or
// account never can; revoking it cuts this account's tokens at once; a past
// expiry stays expired, none never expires. (TestOmniOwnerOAuth; the v7
// Task part went with the envelope)
func TestPortedOwnerOAuth(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "agent_protocol": "v7", "label": "Owner Pi"})
	omniHello(t, a, pi, map[string]any{"session_id": chatSessionEnzoDesktop, "harness": "desktop", "label": "Owner desktop", "features": []any{"operator_open_project"}, "mapped_projects": []any{"mainframe"}})
	otherUser, otherBrowser, _ := omniChatPartner(t, a, "owner-oauth-other@example.com", "other-owner", "Other laptop")
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, ""))
	otherActor := operatorRedeem(t, a, client, approve(otherBrowser, ""))
	otherClient, otherApprove, _ := operatorConsent(t, a)
	other := operatorRedeem(t, a, otherClient, otherApprove(a.token, ""))
	require.NotEqual(t, a.user.Id, otherUser.Id)
	for token, id := range map[string]string{duet: sessionTwo, other: coreSessionTwin, otherActor: coreSessionMate} {
		omniHello(t, a, token, map[string]any{"session_id": id, "harness": "desktop", "idle": true, "label": "Megamind broker"})
	}
	start := map[string]any{"project": "mainframe"}
	provenance := func(token, session string, n int) string {
		t.Helper()
		a.send(t, token, session, map[string]any{"to": sessionOne, "body": "Review the change", "request_id": omniUUIDn(n)})
		items := a.take(t, pi, sessionOne)
		require.Len(t, items, 1)
		return items[0]["parts"].([]any)[0].(map[string]any)["provenance"].(string)
	}
	denied := func(token, session string) {
		t.Helper()
		// A message is a member agent's, never the owner's own words.
		require.NotEqual(t, "owner_oauth", provenance(token, session, len(session)+int(session[0])))
		call := map[string]any{"session_id": session}
		for k, v := range start {
			call[k] = v
		}
		require.Contains(t, []string{"forbidden", "scope_missing"}, a.toolError(t, token, "start_session", call))
	}
	denied(duet, sessionTwo)
	_, err := a.app.DB().Insert("mm_operator_grants", dbx.Params{"id": "ownergrant00001", "actor": a.user.Id, "oauth_client_id": client, "scopes": `["owner"]`, "expires_at": "2099-01-01 00:00:00.000Z"}).Execute()
	require.NoError(t, err)
	denied(other, coreSessionTwin)
	denied(otherActor, coreSessionMate)

	sent := a.send(t, duet, sessionTwo, map[string]any{"to": sessionOne, "body": "Review the change", "request_id": omniUUIDn(990)})
	require.NotEmpty(t, sent["id"])
	received := pageItems(a.inbox(t, pi, sessionOne))
	require.Len(t, received, 1)
	require.Equal(t, "person", received[0]["author_kind"], "the owner's own words, typed through the client")
	require.Equal(t, "oauth", received[0]["from_via"])
	require.Equal(t, a.user.Id, received[0]["from_owner_id"])

	opened := a.tool(t, duet, "start_session", map[string]any{"session_id": sessionTwo, "project": "mainframe", "prompt": "Run the tests"})
	command, _ := opened["command_id"].(string)
	if command == "" {
		command, _ = opened["pending"].(map[string]any)["await_id"].(string)
	}
	require.NotEmpty(t, command, "%v", opened)
	waitFor := func(token, session, id string) map[string]any {
		return a.tool(t, token, "wait_for", map[string]any{"session_id": session, "ids": []any{id}, "timeout_s": 0})
	}
	require.Equal(t, []any{command}, waitFor(duet, sessionTwo, command)["pending"])
	// Another client's command is none of its business.
	require.Equal(t, "not_found", a.toolError(t, other, "wait_for", map[string]any{"session_id": coreSessionTwin, "ids": []any{command}, "timeout_s": 0}))
	_, held := a.heldCall(t, duet, sessionTwo, "read_session", map[string]any{"session": sessionOne, "view": "transcript"})
	require.NotEmpty(t, pendingCommand(t, a, sessionOne, "session_transcript"))
	closable := "abcdef33-3333-4333-8333-333333333333"
	omniHello(t, a, pi, map[string]any{"session_id": closable, "project_id": "mainframe", "harness": "pi", "label": "Closable"})
	require.NotEmpty(t, a.tool(t, duet, "stop_session", map[string]any{"session_id": sessionTwo, "session": closable})["command_id"])
	require.Contains(t, []string{"forbidden", "scope_missing"}, a.toolError(t, other, "stop_session", map[string]any{"session_id": coreSessionTwin, "session": sessionOne}))
	require.Contains(t, []string{"forbidden", "scope_missing"}, a.toolError(t, otherActor, "stop_session", map[string]any{"session_id": coreSessionMate, "session": sessionOne}))
	a.tool(t, pi, "bye", map[string]any{"session_id": sessionOne, "summary": "done"})
	held()

	tools := func(token string) int {
		return a.request("POST", oauthMCP, token, omniRPCBody("tools/list", nil)).Code
	}
	require.Equal(t, 204, a.request("DELETE", operatorGrants+"/ownergrant00001", pi, nil).Code)
	require.Equal(t, 401, tools(duet))
	require.Equal(t, 200, tools(otherActor))
	require.Equal(t, 200, tools(other))
	again := operatorRedeem(t, a, client, approve(a.token, ""))
	omniHello(t, a, again, map[string]any{"session_id": chatSessionEnzoNew, "harness": "desktop", "idle": true, "label": "Megamind broker"})
	startAgain := map[string]any{"session_id": chatSessionEnzoNew, "project": "mainframe"}
	require.Contains(t, []string{"forbidden", "scope_missing"}, a.toolError(t, again, "start_session", startAgain))
	_, err = a.app.DB().Update("mm_operator_grants", dbx.Params{"revoked_at": "", "expires_at": "2000-01-01 00:00:00.000Z"}, dbx.HashExp{"id": "ownergrant00001"}).Execute()
	require.NoError(t, err)
	require.Contains(t, []string{"forbidden", "scope_missing"}, a.toolError(t, again, "start_session", startAgain))
	_, err = a.app.DB().Update("mm_operator_grants", dbx.Params{"expires_at": ""}, dbx.HashExp{"id": "ownergrant00001"}).Execute()
	require.NoError(t, err)
	reopened := a.tool(t, again, "start_session", startAgain)
	require.True(t, reopened["command_id"] != nil || reopened["pending"] != nil, "%v", reopened)
}

// Operator grants come from the consent page only; tools/list follows them
// (close lists stop_session, open lists start_session, a new consent
// replaces the scopes); a revoked or expired grant refuses, and every
// refusal is audited. (TestOmniOperatorGrants)
func TestPortedOperatorGrants(t *testing.T) {
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	client, approve, path := operatorConsent(t, a)
	page := a.request("GET", path, "", nil)
	require.Equal(t, 200, page.Code)
	require.Equal(t, 5, strings.Count(page.Body.String(), `type="checkbox"`))
	require.NotContains(t, page.Body.String(), ` checked`)
	require.Equal(t, 401, approve(pi, "close").Code)
	require.Contains(t, []int{404, 405}, a.request("POST", operatorGrants, pi, map[string]any{"oauth_client_id": client, "scopes": []string{"close"}}).Code)
	duet := operatorRedeem(t, a, client, approve(a.token, ""))
	omniHello(t, a, duet, map[string]any{"session_id": sessionTwo, "harness": "desktop", "idle": true, "label": "Megamind broker"})
	omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "harness": "pi", "label": "Owner Pi session"})
	list := func(token string) []any {
		return omniJSON(t, a.request("GET", operatorGrants, token, nil), 200)["items"].([]any)
	}
	require.Empty(t, list(duet))
	require.Equal(t, 401, approve(duet, "close").Code)
	has := func(name string) bool {
		for _, v := range omniJSON(t, a.request("POST", oauthMCP, duet, omniRPCBody("tools/list", nil)), 200)["result"].(map[string]any)["tools"].([]any) {
			if v.(map[string]any)["name"] == name {
				return true
			}
		}
		return false
	}
	require.False(t, has("stop_session"))
	require.NotEmpty(t, a.toolError(t, duet, "stop_session", map[string]any{"session_id": sessionTwo, "session": sessionOne}))
	omniJSON(t, approve(a.token, "close read"), 200)
	require.True(t, has("stop_session"))
	require.True(t, has("read_session"))
	require.False(t, has("start_session"))
	grant := list(pi)[0].(map[string]any)
	require.Equal(t, "consent", grant["created_via"])
	require.Equal(t, client, grant["oauth_client_id"])
	omniJSON(t, approve(a.token, "open"), 200)
	require.False(t, has("stop_session"))
	require.True(t, has("start_session"))
	require.Len(t, list(pi), 1)
	require.Equal(t, 204, a.request("DELETE", operatorGrants+"/"+grant["id"].(string), pi, nil).Code)
	open := map[string]any{"session_id": sessionTwo, "cwd": "/repo"}
	require.NotEmpty(t, a.toolError(t, duet, "start_session", open))
	omniJSON(t, approve(a.token, "open"), 200)
	_, err := a.app.DB().Update("mm_operator_grants", dbx.Params{"expires_at": "2000-01-01 00:00:00.000Z"}, dbx.HashExp{"id": grant["id"]}).Execute()
	require.NoError(t, err)
	require.NotEmpty(t, a.toolError(t, duet, "start_session", open))
	require.Equal(t, 404, a.request("DELETE", "/api/arca/me/operator-grants/"+grant["id"].(string), pi, nil).Code)
	audit := omniJSON(t, a.request("GET", "/api/omni/me/operator-audit?limit=3", pi, nil), 200)["items"].([]any)
	require.Len(t, audit, 3)
	for _, item := range audit {
		require.Contains(t, []any{"forbidden", "scope_missing", "unsupported_feature"}, item.(map[string]any)["error_code"])
	}
}

// start_session by project: only a desktop of the caller that maps the
// project opens it; a legacy desktop opens by folder only; mapped projects
// are ids, never paths; list_projects shows the caller's devices only, and
// list_sessions the project's sessions with device, status and activity.
// (TestOmniOperatorOpenByProject)
func TestPortedOperatorOpenByProject(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, device := a.enroll(t)
	_, otherBrowser, other := omniChatPartner(t, a, "project-other@example.com", "project-other", "Other laptop")
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, ""))
	otherActor := operatorRedeem(t, a, client, approve(otherBrowser, ""))
	_, err := a.app.DB().Insert("mm_operator_grants", dbx.Params{"id": "projectgrant001", "actor": a.user.Id, "oauth_client_id": client, "scopes": `["owner"]`, "expires_at": "2099-01-01 00:00:00.000Z"}).Execute()
	require.NoError(t, err)
	omniHello(t, a, duet, map[string]any{"session_id": sessionTwo, "harness": "desktop", "idle": true, "label": "Megamind broker"})
	omniHello(t, a, otherActor, map[string]any{"session_id": coreSessionMate, "harness": "desktop", "idle": true, "label": "Megamind broker"})
	start := func(token, session string, args map[string]any) map[string]any {
		call := map[string]any{"session_id": session, "harness": "pi"}
		for k, v := range args {
			call[k] = v
		}
		return omniToolPayload(t, omniJSON(t, a.mcpCall(token, "start_session", call), 200))
	}
	refused := func(token, session string, args map[string]any) string {
		out := start(token, session, args)
		f, ok := out["error"].(map[string]any)
		require.True(t, ok, "%v", out)
		if detail, ok := f["detail"].(map[string]any); ok && detail["reason"] != nil {
			return f["code"].(string) + ":" + detail["reason"].(string)
		}
		return f["code"].(string)
	}
	commandOf := func(out map[string]any) string {
		if id, ok := out["command_id"].(string); ok {
			return id
		}
		pending, _ := out["pending"].(map[string]any)
		id, _ := pending["await_id"].(string)
		require.NotEmpty(t, id, "%v", out)
		return id
	}
	// A legacy desktop opens only by folder.
	omniHello(t, a, pi, map[string]any{"session_id": chatSessionEnzoDesktop, "harness": "desktop", "label": "Owner desktop"})
	require.Equal(t, "invalid_request:project_not_mapped", refused(duet, sessionTwo, map[string]any{"project": "mainframe"}), "a legacy desktop cannot resolve a project")
	require.NotEmpty(t, commandOf(start(duet, sessionTwo, map[string]any{"cwd": "/repo/mainframe"})))
	require.Equal(t, "invalid_request", a.toolError(t, pi, "hello", map[string]any{"session_id": sessionOne, "harness": "pi", "project_id": "mainframe", "label": "Owner Pi session", "mapped_projects": []any{"mainframe"}}))
	require.Equal(t, "invalid_request", a.toolError(t, pi, "hello", map[string]any{"session_id": chatSessionEnzoDesktop, "harness": "desktop", "project_id": "desktop", "label": "Owner desktop", "mapped_projects": []any{"../etc"}}))
	// mm advertises project opens and reports mapped project ids.
	omniHello(t, a, pi, map[string]any{"session_id": chatSessionEnzoDesktop, "harness": "desktop", "label": "Owner desktop",
		"features": []any{"inbox_open_v2", "operator_open_project"}, "mapped_projects": []any{"mainframe"}})
	omniHello(t, a, other, map[string]any{"session_id": coreSessionTwin, "harness": "desktop", "label": "Other desktop",
		"features": []any{"operator_open_project"}, "mapped_projects": []any{"mainframe", "pi"}})
	command, err := a.app.FindRecordById("mm_device_commands", commandOf(start(duet, sessionTwo, map[string]any{"project": "mainframe"})))
	require.NoError(t, err)
	require.Equal(t, device, command.GetString("device"))
	var args map[string]any
	require.NoError(t, command.UnmarshalJSONField("args", &args))
	require.Equal(t, "pi", args["harness"])
	require.Equal(t, "mainframe", args["project_id"])
	require.Equal(t, "invalid_request:project_not_mapped", refused(duet, sessionTwo, map[string]any{"project": "pi"}), "another person's mapping does not count")
	require.Equal(t, "not_found", refused(duet, sessionTwo, map[string]any{"project": "unknown"}), "no such project")
	require.Contains(t, refused(duet, sessionTwo, map[string]any{"project": "mainframe", "cwd": "/repo/mainframe"}), "invalid_request")
	require.Contains(t, refused(duet, sessionTwo, map[string]any{}), "invalid_request")
	// A member without a grant from this owner cannot open on the owner's desktop.
	require.Contains(t, []string{"forbidden", "scope_missing"}, refused(otherActor, coreSessionMate, map[string]any{"project": "mainframe"}))
	projects := a.tool(t, duet, "list_projects", map[string]any{"session_id": sessionTwo})["items"].([]any)
	devices := map[string]any{}
	for _, raw := range projects {
		p := raw.(map[string]any)
		devices[p["id"].(string)] = p["devices"]
	}
	require.Equal(t, []any{map[string]any{"id": device, "label": "Engineering laptop", "open": true}}, devices["mainframe"])
	require.Equal(t, []any{}, devices["pi"], "only the caller's devices are listed")
	omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "harness": "pi", "project_id": "mainframe", "label": "Owner Pi session", "last_input_at": "2026-01-02T03:04:05Z"})
	who := a.tool(t, duet, "list_sessions", map[string]any{"session_id": sessionTwo, "project": "mainframe"})
	sessions := omniPersonByHandle(t, who, "omni-user")["sessions"].([]any)
	require.Len(t, sessions, 1)
	session := sessions[0].(map[string]any)
	require.Equal(t, sessionOne, session["session_id"])
	require.Equal(t, device, session["device_id"])
	require.Equal(t, "2026-01-02T03:04:05Z", session["last_input_at"])
	require.Contains(t, []any{"working", "idle"}, session["status"])
	require.NotEmpty(t, session["last_seen"])
}

// The Duet asks as its owner: the request names the owner; with no session
// of its own it is told to address a session or start one; once a session
// of the owner is live the same ask goes. (TestDuetHubOwnerName,
// TestDuetHubSelf; the v7 Task part went with the envelope)
func TestPortedDuetAsksAsOwner(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	a.user.Set("handle", "gabriel")
	require.NoError(t, a.app.Save(a.user))
	pi, _ := a.enroll(t)
	duet := duetOwner(t, a)
	session := omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "label": "test session"})["session"].(map[string]any)
	require.Equal(t, "gabriel", session["owner_name"])
	req := a.delegate(t, duet, sessionTwo, map[string]any{"to": sessionOne, "title": "Check", "body": "Check", "request_id": uuid.NewString()})
	stored, err := megamind.LegacyRecordForTest(a.app, "mm_requests", req["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "gabriel", stored.GetString("from_owner_name"))

	// To the owner as a person, about a project with no live session of theirs.
	a.tool(t, pi, "bye", map[string]any{"session_id": sessionOne, "summary": "done"})
	ask := map[string]any{"session_id": sessionTwo, "to": "@gabriel", "project": "pi", "title": "Check", "body": "Check", "request_id": uuid.NewString()}
	f := a.toolFailure(t, duet, "delegate_task", ask)
	require.Equal(t, "no_active_session", f["code"])
	before, err := a.app.CountRecords("items", dbx.HashExp{"kind": "ask"})
	require.NoError(t, err)
	matrixSession(t, a, pi, coreSessionTwin, "pi", nil)
	a.tool(t, duet, "delegate_task", ask)
	after, err := a.app.CountRecords("items", dbx.HashExp{"kind": "ask"})
	require.NoError(t, err)
	require.Equal(t, before+1, after)
}
