package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestTeamTools(t *testing.T) {
	for _, tc := range []struct {
		review bool
		access string
		want   []string
	}{
		{false, "", []string{"delegate_task", "read_board", "reply_request", "request_approval", "send_message"}},
		{true, "", []string{"read_board", "reply_request"}},
		{false, "read", []string{"read_board", "reply_request", "send_message"}},
		{false, "change", []string{"read_board", "reply_request", "request_approval", "send_message"}},
		{true, "change", []string{"read_board", "reply_request"}},
	} {
		team := Team{Review: tc.review, Worker: tc.access != "", Access: tc.access}
		reply := team.dispatch(nil, request{Method: "tools/list"})
		var list struct {
			Tools []struct {
				Name, Description string
				InputSchema       struct{ Properties map[string]any }
			}
		}
		if err := json.Unmarshal(reply.Result, &list); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tool := range list.Tools {
			names = append(names, tool.Name)
			if _, to := tool.InputSchema.Properties["to"]; tool.Name == "send_message" && to != (tc.access != "") {
				t.Errorf("access=%q: send_message has to: %v", tc.access, to)
			}
			if len(tool.Description) >= 250 {
				t.Errorf("%s: %d characters", tool.Name, len(tool.Description))
			}
		}
		slices.Sort(names)
		if !slices.Equal(names, tc.want) {
			t.Errorf("review=%v access=%q: %v, want %v", tc.review, tc.access, names, tc.want)
		}
	}
}

type teamCalls []string

func (c *teamCalls) Report(_ *http.Request, status, result string) (string, string) {
	*c = append(*c, "report "+status+" "+result)
	return "", ""
}

func (c *teamCalls) Approve(_ *http.Request, title, why, command string) (map[string]any, string, string) {
	*c = append(*c, "approve "+title+" "+why+" "+command)
	return object{}, "", ""
}

func TestTeamCalls(t *testing.T) {
	report := object{"id": "run", "status": "done", "result": "fixed"}
	approval := object{"title": "ship", "why": "ready", "command": "ship"}
	cancel := object{"id": "other", "status": "cancelled", "result": "not forwarded"}
	for _, tc := range []struct {
		session string
		review  bool
		name    string
		args    object
		want    string // no call on refusal
	}{
		{"", false, "read_board", object{}, ""},
		{"", false, "reply_request", report, ""},
		{"", false, "request_approval", approval, ""},
		{mine, false, "get_status", object{}, ""},
		{mine, false, "read_channels", object{}, ""},
		{mine, true, "read_channels", object{}, ""},
		{mine, true, "send_message", object{"body": "hi"}, ""},
		{mine, false, "read_board", object{"session_id": "other"}, ""},
		{mine, false, "read_board", object{"post": 1}, ""},
		{mine, false, "send_message", object{}, ""},
		{mine, false, "send_message", object{"body": "hi", "to": "@team"}, ""},
		{mine, false, "delegate_task", object{"to": "team", "title": "fix", "body": "it"}, ""},
		{mine, false, "reply_request", object{"id": "run", "status": "unknown"}, ""},
		{mine, false, "reply_request", object{"id": "other", "status": "done"}, ""},
		{mine, true, "reply_request", cancel, ""},
		{mine, true, "reply_request", object{"id": "run", "status": "cancelled"}, ""},
		{mine, false, "read_board", object{}, `hub {}`},
		{mine, true, "read_board", object{"post": "p", "project": "site"}, `hub {"post":"p","project":"site"}`},
		{mine, false, "send_message", object{"body": " hi ", "reply_to": "p"}, `hub {"body":"hi","reply_to":"p","to":"board"}`},
		{mine, false, "delegate_task", object{"to": "@team", "title": "fix", "body": "it"}, `hub {"body":"it","title":"fix","to":"@team"}`},
		{mine, false, "reply_request", cancel, `hub {"id":"other","status":"cancelled"}`},
		{mine, false, "reply_request", report, "report done fixed"},
		{mine, true, "reply_request", report, "report done fixed"},
		{mine, false, "request_approval", approval, "approve ship ready ship"},
	} {
		var calls teamCalls
		team := Team{Company: "blue", Session: tc.session, Run: "run", Review: tc.review, Act: &calls}
		team.Hub = func(_ context.Context, slug, method string, params any) (Reply, error) {
			p := params.(CallParams)
			if slug != "blue" || method != "tools/call" || p.Name != tc.name || string(p.Meta) != string(raw(object{SessionMeta: mine})) {
				t.Errorf("unexpected hub call: %s %s %s", slug, method, raw(p))
			}
			calls = append(calls, "hub "+string(raw(p.Arguments)))
			return toolResult("ok"), nil
		}
		params := object{"name": tc.name, "arguments": tc.args, "_meta": object{SessionMeta: "other"}}
		reply := team.dispatch(httptest.NewRequest("POST", "/mcp", nil), request{Method: "tools/call", Params: raw(params)})
		var result struct{ IsError bool }
		var want []string
		if tc.want != "" {
			want = []string{tc.want}
		}
		if json.Unmarshal(reply.Result, &result) != nil || result.IsError != (tc.want == "") || !slices.Equal(calls, want) {
			t.Errorf("%s %v (session=%q review=%v): %v, want %v; reply %s", tc.name, tc.args, tc.session, tc.review, calls, want, reply.Result)
		}
	}
}

func TestWorkerCalls(t *testing.T) {
	for _, tc := range []struct {
		name string
		args object
		want string
	}{
		{"read_channels", object{}, ""},
		{"send_message", object{"body": "hi"}, `{"body":"hi","to":"board"}`},
		{"send_message", object{"body": "hi", "to": " abcdefghijklmno "}, `{"body":"hi","to":"abcdefghijklmno"}`},
		{"send_message", object{"body": "hi", "to": ""}, `{"body":"hi","to":"board"}`},
		{"send_message", object{"body": "hi", "to": []any{"abcdefghijklmno"}}, ""},
		{"send_message", object{"to": "abcdefghijklmno"}, ""},
		{"send_message", object{"body": "hi", "reply_to": "other"}, ""},
		{"reply_request", object{"id": "other", "status": "cancelled"}, ""},
		{"delegate_task", object{"to": "@team", "title": "fix", "body": "it"}, ""},
		{"request_approval", object{"title": "go", "why": "ready", "command": "true"}, ""},
	} {
		team := Team{Session: mine, Worker: true, Access: "read", Run: "run"}
		var got string
		team.Hub = func(_ context.Context, _, _ string, params any) (Reply, error) {
			p := params.(CallParams)
			if string(p.Meta) != string(raw(object{SessionMeta: mine})) {
				t.Fatal("missing session")
			}
			got = string(raw(p.Arguments))
			return toolResult("ok"), nil
		}
		params := object{"name": tc.name, "arguments": tc.args}
		reply := team.dispatch(httptest.NewRequest("POST", "/mcp", nil), request{Method: "tools/call", Params: raw(params)})
		var result struct{ IsError bool }
		if json.Unmarshal(reply.Result, &result) != nil || result.IsError != (tc.want == "") || got != tc.want {
			t.Errorf("%s %v: %s, want %s; reply %s", tc.name, tc.args, got, tc.want, reply.Result)
		}
	}
}

// What the server says of a worker that cannot be written to reaches the session whole.
func TestWorkerRefusal(t *testing.T) {
	const refusal = `{"content":[{"type":"text","text":"{\"error\":{\"field\":\"to\",\"candidates\":[{\"id\":\"abcdefghijklmno\"}]}}"}],"isError":true}`
	team := Team{Session: mine, Worker: true, Access: "read", Run: "run"}
	team.Hub = func(context.Context, string, string, any) (Reply, error) {
		return Reply{Result: json.RawMessage(refusal)}, nil
	}
	params := raw(object{"name": "send_message", "arguments": object{"body": "hi", "to": "gone"}})
	if reply := team.dispatch(httptest.NewRequest("POST", "/mcp", nil), request{Method: "tools/call", Params: params}); string(reply.Result) != refusal {
		t.Errorf("%s", reply.Result)
	}
}
