package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestTeamTools(t *testing.T) {
	for _, tc := range []struct {
		review bool
		access string
		want   []string
	}{
		{false, "hive", []string{"read_board", "reply_request", "send_message"}},
		{false, "", []string{"delegate_task", "read_board", "reply_request", "request_approval", "send_message"}},
		{true, "", []string{"read_board", "reply_request"}},
		{false, "read", []string{"read_board", "reply_request", "send_message"}},
		{false, "change", []string{"read_board", "reply_request", "request_approval", "send_message"}},
		{true, "change", []string{"read_board", "reply_request"}},
	} {
		team := Team{Review: tc.review, Worker: tc.access != "", Access: tc.access}
		if tc.access == "hive" { // a change worker of the hive
			team.Hive, team.Access = true, "change"
		}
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

func (c *teamCalls) Says(tool, text string) (string, string) {
	if strings.Contains(text, "Marlene") {
		return "private_words", "Say it in your own words."
	}
	return "", ""
}

func (c *teamCalls) Approve(_ *http.Request, title, why, command string) (map[string]any, string, string) {
	*c = append(*c, "approve "+title+" "+why+" "+command)
	return object{}, "", ""
}

func (c *teamCalls) GitHub(_ *http.Request, project string, issue int, commit string) (map[string]any, string, string) {
	return map[string]any{"text": fmt.Sprint(project, " ", issue, " ", commit)}, "", ""
}

func (c *teamCalls) RemoteBranch(_ *http.Request, project string) string {
	return map[string]string{"shop": "trunk"}[project]
}

func (c *teamCalls) ShowLanding(_ *http.Request, project, id, commit, before string) {
	*c = append(*c, strings.TrimSpace("show "+project+" "+id+" "+commit+" "+before))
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

// hiveTeam is a session of the hive, whose chats gave one reference.
func hiveTeam(t *testing.T, calls *teamCalls) Team {
	team := Team{Company: "blue", Session: mine, Run: "run", Hive: true, Act: calls, Channels: &ChannelSession{Company: "blue",
		Read: func(_ context.Context, q ChannelRequest) (any, error) {
			*calls = append(*calls, "read "+q.Chat)
			return object{"items": []any{"a quote"}}, nil
		},
		Issued: func(sources json.RawMessage) bool { return strings.Contains(string(sources), goodRef) }}}
	team.Hub = func(_ context.Context, slug, method string, params any) (Reply, error) {
		p := params.(CallParams)
		if slug != "blue" || method != "tools/call" || string(p.Meta) != string(raw(object{SessionMeta: mine})) {
			t.Errorf("unexpected hub call: %s %s %s", slug, method, raw(p))
		}
		*calls = append(*calls, p.Name+" "+string(raw(p.Arguments)))
		switch p.Name {
		case "read_workers":
			return toolResult(`{"project":"shop"}`), nil
		case "hive_land":
			if p.Arguments["undo"] != nil {
				return toolResult(`{"id":"act1","state":"open","act":"revert","commit":"abc","before":"def","landed":"abc"}`), nil
			}
			return toolResult(`{"id":"act1","state":"open","act":"land","commit":"abc","before":""}`), nil
		}
		return toolResult("ok"), nil
	}
	return team
}

const goodRef = "ref_0123456789abcdef0123456789abcdef"

func TestHiveTools(t *testing.T) {
	var calls teamCalls
	team := hiveTeam(t, &calls)
	var list struct {
		Tools []struct{ Name, Description string }
	}
	if err := json.Unmarshal(team.dispatch(nil, request{Method: "tools/list"}).Result, &list); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		if len(tool.Description) >= 250 {
			t.Errorf("%s: %d characters", tool.Name, len(tool.Description))
		}
	}
	slices.Sort(names)
	want := []string{"correct_workers", "end_workers", "hive_check", "hive_github", "hive_land", "hive_look", "hive_settle", "hive_steer", "read_board", "read_channels", "read_workers", "reply_request", "send_message", "start_workers"}
	if !slices.Equal(names, want) {
		t.Errorf("%v, want %v", names, want)
	}
	others := teamCalls{}
	for _, other := range []Team{{Company: "blue", Session: mine, Run: "run", Act: &others}, {Company: "blue", Session: mine, Run: "run", Act: &others, Worker: true, Access: "change"}} {
		other.Channels, other.Hub = team.Channels, team.Hub
		for _, name := range names {
			if name == "read_board" || name == "reply_request" || name == "send_message" {
				continue
			}
			params := raw(object{"name": name, "arguments": object{}})
			if reply := other.dispatch(httptest.NewRequest("POST", "/mcp", nil), request{Method: "tools/call", Params: params}); !strings.Contains(string(reply.Result), "not_available") {
				t.Errorf("worker=%v has %s: %s", other.Worker, name, reply.Result)
			}
		}
	}
	if len(calls)+len(others) != 0 {
		t.Errorf("reached %v %v", calls, others)
	}
}

func TestHiveCalls(t *testing.T) {
	workers := []any{object{"title": "find it", "brief": "look", "access": "read", "model": "a/b"}}
	source := func(ref string) []any { return []any{object{"channel": "whatsapp", "ref": ref}} }
	for _, tc := range []struct {
		name string
		args object
		want []string // none on refusal
	}{
		{"start_workers", object{"title": "x", "goal": "y", "project": "shop", "workers": workers, "sources": source(goodRef), "max_parallel": 2}, []string{
			`start_workers {"goal":"y","max_parallel":2,"project":"shop","sources":[{"channel":"whatsapp","ref":"` + goodRef + `"}],"title":"x","workers":[{"access":"read","brief":"look","model":"a/b","title":"find it"}]}`}},
		{"start_workers", object{"title": "x", "sources": source("ref_ffffffffffffffffffffffffffffffff")}, nil},
		{"start_workers", object{"task": "t", "budget_usd": 5}, nil},
		{"start_workers", object{"task": "t", "company": "red"}, nil},
		{"correct_workers", object{"task": "t", "text": "round it"}, []string{`correct_workers {"task":"t","text":"round it"}`}},
		{"correct_workers", object{"text": "go on", "freeze": false, "project": "shop"}, nil},
		{"correct_workers", object{"task": "t", "text": "go on", "freeze": false}, nil},
		{"end_workers", object{"task": "t", "status": "done", "decisions": []any{"a"}}, []string{`end_workers {"decisions":["a"],"status":"done","task":"t"}`}},
		{"read_channels", object{"channel": "whatsapp", "chat": "chat_1"}, []string{"read chat_1"}},
		{"read_channels", object{"query": "everywhere"}, nil},
		{"hive_look", object{}, []string{"hive_look {}"}},
		{"hive_steer", object{"session": mine, "text": "main moved"}, []string{`hive_steer {"session":"` + mine + `","text":"main moved"}`}},
		{"hive_steer", object{"session": mine, "text": strings.Repeat("a", 1001)}, nil},
		{"hive_land", object{"work": "t", "why": "checked"}, []string{`read_workers {"task":"t"}`, `hive_land {"branch":"trunk","why":"checked","work":"t"}`, "show shop act1 abc"}},
		{"hive_land", object{"work": "t", "why": "it broke", "undo": true}, []string{`read_workers {"task":"t"}`, `hive_land {"branch":"trunk","undo":true,"why":"it broke","work":"t"}`, "show shop act1 abc def"}},
		{"hive_land", object{"work": "t", "why": "checked", "branch": "mine"}, nil},
		{"hive_check", object{"project": "shop", "command": "make test", "why": "it runs all"}, []string{`hive_check {"branch":"trunk","command":"make test","project":"shop","why":"it runs all"}`}},
		{"hive_check", object{"project": "far", "command": "make test", "why": "it runs all"}, []string{`hive_check {"command":"make test","project":"far","why":"it runs all"}`}},
		{"hive_settle", object{"signal": "s", "state": "closed", "text": "checks pass"}, []string{`hive_settle {"signal":"s","state":"closed","text":"checks pass"}`}},
		{"hive_settle", object{"signal": "s", "same_as": "r"}, []string{`hive_settle {"same_as":"r","signal":"s"}`}},
		{"hive_settle", object{"signal": "s", "state": "closed", "same_as": "r", "text": "both"}, nil},
		{"hive_settle", object{"signal": "s", "text": "neither"}, nil},
		{"start_workers", object{"title": "x", "goal": "y", "workers": []any{object{"title": "find it", "brief": "ask Marlene", "access": "read", "model": "a/b"}}}, nil},
		{"start_workers", object{"task": "t", "workers": []any{object{"title": "find it", "brief": "look", "access": "read", "model": "Marlene/b"}}}, []string{
			`start_workers {"task":"t","workers":[{"access":"read","brief":"look","model":"Marlene/b","title":"find it"}]}`}},
		{"end_workers", object{"task": "t", "status": "done", "decisions": []any{"for Marlene"}}, nil},
		{"hive_land", object{"work": "t", "why": "Marlene waits"}, nil},
		{"hive_settle", object{"signal": "github:Marlene/shop:issue:1", "state": "dropped", "text": "nothing to do"}, []string{`hive_settle {"signal":"github:Marlene/shop:issue:1","state":"dropped","text":"nothing to do"}`}},
		{"send_message", object{"body": "Marlene waits"}, nil},
		{"reply_request", object{"id": "run", "status": "done", "result": "Marlene is happy"}, nil},
		{"read_channels", object{"channel": "whatsapp", "chat": "chat_1", "query": "Marlene"}, []string{"read chat_1"}},
		{"request_approval", object{"title": "a", "why": "b", "command": "c"}, nil},
		{"delegate_task", object{"to": "@team", "title": "fix", "body": "it"}, nil},
		{"reply_request", object{"id": "other", "status": "cancelled"}, nil},
	} {
		var calls teamCalls
		team := hiveTeam(t, &calls)
		params := raw(object{"name": tc.name, "arguments": tc.args})
		reply := team.dispatch(httptest.NewRequest("POST", "/mcp", nil), request{Method: "tools/call", Params: params})
		var result struct{ IsError bool }
		if json.Unmarshal(reply.Result, &result) != nil || result.IsError != (tc.want == nil) || !slices.Equal(calls, tc.want) {
			t.Errorf("%s %v: %q, want %q; reply %s", tc.name, tc.args, calls, tc.want, reply.Result)
		}
	}
}
