package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Sessions on this computer as mm lists them for the caller (mine, of
// account A): ownID is A's; otherID and otherTwin are another account's.
const (
	ownID     = "aaaaaaaa-1111-4000-8000-000000000001"
	otherID   = "bbbbbbbb-2222-4000-8000-000000000002"
	otherTwin = "cccccccc-3333-4000-8000-000000000003"
)

// accountsLocal is a local API whose list marks another account's sessions
// and that refuses, like mm, a steer, stop or transcript aimed at them.
type accountsLocal struct {
	mu    sync.Mutex
	calls []string // "METHOD path to_session_id"
	list  string   // the from_session_id the list was read for
}

func (a *accountsLocal) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		to, _ := body["to_session_id"].(string)
		route := r.Method + " " + r.URL.Path
		if strings.HasPrefix(r.URL.Path, "/v1/local/sessions/") && strings.HasSuffix(r.URL.Path, "/close") {
			to = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/local/sessions/"), "/close")
			route = "POST close"
		}
		refuse := func() {
			w.WriteHeader(403)
			io.WriteString(w, `{"error":"not_your_session","message":"that session belongs to another account on this computer"}`)
		}
		switch route {
		case "GET /v1/sessions/" + mine:
			fmt.Fprintf(w, `{"session_id":%q,"company":"blue"}`, mine)
			return
		case "GET /v1/local/sessions":
			a.mu.Lock()
			a.list = r.URL.Query().Get("from_session_id")
			a.mu.Unlock()
			fmt.Fprintf(w, `{"items":[{"session_id":%q,"label":"builder"},{"session_id":%q,"label":"reviewer","other_account":true},{"session_id":%q,"label":"builder","other_account":true}]}`, ownID, otherID, otherTwin)
			return
		}
		a.mu.Lock()
		a.calls = append(a.calls, route+" "+to)
		a.mu.Unlock()
		other := to == otherID || to == otherTwin
		switch route {
		case "POST /v1/local/messages":
			if other && body["steer"] != nil {
				refuse()
				return
			}
			io.WriteString(w, `{"id":"ABCDEFGHIJKLMNOPQRSTUVWXYZ","state":"queued"}`)
		case "POST close", "POST /v1/local/transcript":
			if other {
				refuse()
				return
			}
			io.WriteString(w, `{"session_id":"`+to+`"}`)
		default:
			t.Errorf("unexpected local call %s", route)
			http.NotFound(w, r)
		}
	})
}

// mm resolves a label or a prefix only among the caller's account's sessions
// (else the address goes to the hubs, as before); a full session id reaches
// any local session, where mm refuses steer, stop and transcript of another
// account's session with not_your_session and still delivers a plain message.
func TestLocalAddressesRespectAccounts(t *testing.T) {
	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
		want string // "local <to>", "hub" or "not_your_session"
	}{
		{"label of mine, twin of another account skipped", "send_message", map[string]any{"to": "builder", "body": "hi"}, "local " + ownID},
		{"prefix of mine", "send_message", map[string]any{"to": "aaaaaaaa", "body": "hi"}, "local " + ownID},
		{"label of another account", "send_message", map[string]any{"to": "reviewer", "body": "hi"}, "hub"},
		{"prefix of another account", "send_message", map[string]any{"to": "bbbbbbbb", "body": "hi"}, "hub"},
		{"full id of another account: plain message delivered", "send_message", map[string]any{"to": otherID, "body": "hi"}, "local " + otherID},
		{"steer by label of mine", "steer_session", map[string]any{"session": "builder", "input": "go", "mode": "interrupt"}, "local " + ownID},
		{"steer by label of another account", "steer_session", map[string]any{"session": "reviewer", "input": "go"}, "hub"},
		{"steer by full id of another account", "steer_session", map[string]any{"session": otherID, "input": "go", "mode": "interrupt"}, "not_your_session"},
		{"stop by prefix of mine", "stop_session", map[string]any{"session": "aaaaaaaa"}, "local " + ownID},
		{"stop by prefix of another account", "stop_session", map[string]any{"session": "cccccccc"}, "hub"},
		{"stop by full id of another account", "stop_session", map[string]any{"session": otherID}, "not_your_session"},
		{"transcript by label of mine", "read_session", map[string]any{"session": "builder", "view": "transcript"}, "local " + ownID},
		{"transcript by label of another account", "read_session", map[string]any{"session": "reviewer", "view": "transcript"}, "hub"},
		{"transcript by full id of another account", "read_session", map[string]any{"session": otherID, "view": "transcript"}, "not_your_session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := &accountsLocal{}
			srv := httptest.NewServer(local.handler(t))
			defer srv.Close()
			hubCalls := 0
			s := &Server{Local: Endpoint{URL: srv.URL, Token: "api"}, Companies: func() []string { return []string{"blue"} },
				Hub: func(ctx context.Context, slug, method string, params any) (Reply, error) {
					if method == "tools/list" {
						return success(object{"tools": []object{{"name": "send_message"}, {"name": "steer_session"}, {"name": "stop_session"}, {"name": "read_session"}}}), nil
					}
					hubCalls++
					return success(object{"content": []object{{"type": "text", "text": `{"routed":"hub"}`}}}), nil
				}}
			f := &fixture{s: s}
			text, isError := f.call(t, caller{session: mine}, tc.tool, tc.args)
			local.mu.Lock()
			defer local.mu.Unlock()
			if local.list != mine {
				t.Fatalf("list read for %q, want the caller", local.list)
			}
			switch {
			case tc.want == "hub":
				if isError || hubCalls != 1 || len(local.calls) != 0 {
					t.Fatalf("%s (hub %d, local %v)", text, hubCalls, local.calls)
				}
			case tc.want == "not_your_session":
				if !isError || !strings.Contains(text, `"code":"not_your_session"`) || hubCalls != 0 || len(local.calls) != 1 {
					t.Fatalf("%s (hub %d, local %v)", text, hubCalls, local.calls)
				}
			default:
				to := strings.TrimPrefix(tc.want, "local ")
				if isError || hubCalls != 0 || len(local.calls) != 1 || !strings.HasSuffix(local.calls[0], " "+to) {
					t.Fatalf("%s (hub %d, local %v)", text, hubCalls, local.calls)
				}
			}
		})
	}
}
