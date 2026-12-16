package engine

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"megamind/node/internal/remote"
)

// Space commands from the personal area go to the Desktop (handle
// personal_spaces); mm keeps only the known fields of its answer and fails
// with no_desktop when no App takes them.
func TestPersonalSpacesGoToDesktop(t *testing.T) {
	site := newSite(t)
	h := newHarness(t, site, accA)
	h.login()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	run := func(kind string, args map[string]any) (any, string) {
		raw, _ := json.Marshal(args)
		return h.e.executePersonal(ctx, remote.PersonalCommand{ID: "c1", Kind: kind, Args: raw})
	}
	if _, code := run("spaces", nil); code != "no_desktop" {
		t.Fatalf("without Desktop: %s", code)
	}
	for _, bad := range []map[string]any{
		{"op": "drop", "space": "s1"},
		{"op": "rename", "space": "s1"},
		{"op": "rename", "space": "s1", "name": "a\nb"},
		{"op": "visibility", "space": "s1", "visibility": "company"},
		{"op": "visibility", "space": "s1", "visibility": "everyone", "company": "arca", "project": "x"},
		{"op": "create", "name": "x", "folder": "relative/path"},
		{"op": "delete", "space": "../x y"},
	} {
		if _, code := run("space", bad); code != "invalid_request" && code != "cwd_invalid" {
			t.Fatalf("%v: %s", bad, code)
		}
	}
	app := h.e.Bus.Subscribe(HandlePersonalSpaces)
	defer h.e.Bus.Unsubscribe(app)
	answer := func(data string) {
		var ev PersonalSpacesEvent
		if err := json.Unmarshal(nextEvent(t, app, HandlePersonalSpaces), &ev); err != nil {
			t.Error(err)
			return
		}
		if ev.Account != accA {
			t.Errorf("account: %q", ev.Account)
		}
		res := remote.Result{OK: data != "", Data: json.RawMessage(data)}
		if data == "" {
			res.Code = "free text from the app"
		}
		if err := h.e.AppResult(ev.ID, res); err != nil {
			t.Error(err)
		}
	}
	go answer(`{"spaces":[{"id":"s1","name":"Go Live","folder":"/Users/x/live","tabs":2,"visibility":"only_me","extra":"dropped"},{"id":"s2","name":"Arca","visibility":"company","company":"arca","project":"app","hub_space_id":"abc123"},{"id":"bad id!","name":"x"}]}`)
	out, code := run("spaces", nil)
	raw, _ := json.Marshal(out)
	want := `{"spaces":[{"id":"s1","name":"Go Live","folder":"/Users/x/live","tabs":2,"visibility":"only_me"},{"id":"s2","name":"Arca","tabs":0,"visibility":"company","company":"arca","project":"app","hub_space_id":"abc123"}]}`
	if code != "" || string(raw) != want {
		t.Fatalf("list: %s %s", raw, code)
	}
	go answer(`{"space":{"id":"s3","name":"Teste","visibility":"only_me"}}`)
	out, code = run("space", map[string]any{"op": "create", "name": "Teste"})
	if raw, _ = json.Marshal(out); code != "" || string(raw) != `{"ok":true,"space":{"id":"s3","name":"Teste","tabs":0,"visibility":"only_me"}}` {
		t.Fatalf("create: %s %s", raw, code)
	}
	go answer("")
	if _, code = run("space", map[string]any{"op": "delete", "space": "s3"}); code != "execution_failed" {
		t.Fatalf("failed op: %s", code)
	}
}
