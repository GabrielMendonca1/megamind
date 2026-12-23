package api

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/mcp"
)

// The old Agent (Pi) extension and mm mcp processes of mm 0.5.0 post to an
// unbound /mcp (no ?session=) with the names and arguments mm served before
// the one tool tree. These are the common shapes of real calls in the
// transcripts (/tmp/megamind-intent/audit/usage.md): each must reach the
// current tool for the session it names, never answer session_unbound, and
// count a hit for its old name.
func TestMCPOldExtensionReplay(t *testing.T) {
	c, _, hub, _ := start(t)
	cwd := t.TempDir()
	signInMappedSession(t, c, cwd)
	openSession(t, c, sessionA, cwd, "pi", os.Getpid())
	openSession(t, c, sessionB, t.TempDir(), "pi", os.Getpid())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	unbound := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		var envelope json.RawMessage
		if err := c.Do(ctx, "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}, &envelope); err != nil {
			t.Fatal(err)
		}
		return toolText(t, envelope)
	}
	hubCalls := func(name string) []map[string]any {
		var out []map[string]any
		hub.Lock(func() {
			for _, d := range hub.Devices {
				out = append(out, d.Calls[name]...)
			}
		})
		return out
	}

	// local_send: from_session_id / to_session_id / body (1541 calls).
	text, isError := unbound("local_send", map[string]any{"from_session_id": sessionA, "to_session_id": sessionB, "body": "old ping"})
	if isError {
		t.Fatalf("local_send: %s", text)
	}
	var sent struct{ ID string }
	_ = json.Unmarshal([]byte(text), &sent)
	var inbox struct {
		Items []struct {
			ID, Body string
			From     string `json:"from_session_id"`
		}
		Cursor string
	}
	decodeJSON(t, callAs(t, c, sessionB, "read_inbox", map[string]any{}, false), &inbox)
	// The local item comes first, then the company's (the fixture's).
	if len(inbox.Items) != 2 || inbox.Items[0].Body != "old ping" || inbox.Items[0].From != sessionA || inbox.Items[0].ID != sent.ID {
		t.Fatalf("local_send did not arrive from A: %+v (%s)", inbox, text)
	}
	// ... answered with reply_to, read back with local_read and its cursor.
	if text, isError := unbound("local_send", map[string]any{"from_session_id": sessionB, "to_session_id": sessionA, "body": "old pong", "reply_to": sent.ID}); isError {
		t.Fatalf("local_send reply: %s", text)
	}
	text, isError = unbound("local_read", map[string]any{"session_id": sessionA, "wait_s": 0})
	var page struct {
		Items []struct {
			Body    string
			ReplyTo string `json:"reply_to"`
		}
		Cursor string
	}
	_ = json.Unmarshal([]byte(text), &page)
	if isError || len(page.Items) == 0 || page.Items[0].Body != "old pong" || page.Items[0].ReplyTo != sent.ID {
		t.Fatalf("local_read: %s", text)
	}
	if text, isError := unbound("local_read", map[string]any{"session_id": sessionA, "cursor": page.Cursor, "wait_s": 0}); isError || strings.Contains(text, "old pong") {
		t.Fatalf("local_read with the cursor did not acknowledge: %s", text)
	}

	// local_list with the session_id it never declared (13 schema errors).
	text, isError = unbound("local_list", map[string]any{"session_id": sessionA})
	if isError || !strings.Contains(text, sessionB) {
		t.Fatalf("local_list: %s", text)
	}
	// local_transcript: from/to/max_chars (95 calls).
	sessionCall(t, c, "PUT", "/v1/sessions/"+sessionB+"/transcript", map[string]any{"turns": []map[string]any{{"role": "user", "at": time.Now().UTC().Format(time.RFC3339), "text": "transcript line"}}}, nil)
	if text, isError := unbound("local_transcript", map[string]any{"from_session_id": sessionA, "to_session_id": sessionB, "max_chars": 4000}); isError || !strings.Contains(text, "transcript line") {
		t.Fatalf("local_transcript: %s", text)
	}
	// session_info: the session itself.
	if text, isError := unbound("session_info", map[string]any{"session_id": sessionA}); isError || !strings.Contains(text, sessionA) {
		t.Fatalf("session_info: %s", text)
	}

	// Hub tools by their v8 names: the current tool reaches the hub, for
	// the named session (_meta), never with a session argument.
	hubShapes := []struct {
		old  string
		args map[string]any
		want string
	}{
		{"who", map[string]any{"session_id": sessionA, "company": "lumen", "project_id": "site"}, "list_sessions"},
		{"status", map[string]any{"session_id": sessionA, "scope": "me", "response_format": "concise", "company": "lumen"}, "get_status"},
		{"send", map[string]any{"session_id": sessionA, "to": "@danilo", "body": "hello from the old tree"}, "send_message"},
		{"reply", map[string]any{"session_id": sessionA, "id": "abcdefghijklmno", "status": "accepted"}, "reply_request"},
		{"delegate", map[string]any{"session_id": sessionA, "to": "@danilo", "title": "Fix", "body": "Please"}, "delegate_task"},
		{"read", map[string]any{"session_id": sessionA, "limit": 20, "company": "lumen", "with": "@danilo"}, "read_inbox"},
		{"board", map[string]any{"session_id": sessionA, "limit": 20, "project_id": "site", "company": "lumen"}, "read_board"},
		{"task", map[string]any{"session_id": sessionA, "op": "board", "project_id": "site", "company": "lumen"}, "read_board"},
		{"task", map[string]any{"session_id": sessionA, "op": "claim", "project_id": "site", "company": "lumen", "task": "login", "areas": []string{"server/"}, "mode": "exclusive"}, "claim_area"},
		{"task", map[string]any{"session_id": sessionA, "op": "release", "project_id": "site", "task": "login"}, "release_area"},
		{"search", map[string]any{"session_id": sessionA, "query": "login", "limit": 5, "project_id": "site"}, "search_workspace"},
		{"await", map[string]any{"session_id": sessionA, "ids": []string{"abcdefghijklmno"}, "timeout_s": 0}, "wait_for"},
		{"session_read", map[string]any{"session_id": sessionA, "session": "abcdefghijklmno", "view": "summary", "limit": 5}, "read_session"},
		{"projects", map[string]any{"session_id": sessionA}, "list_projects"},
	}
	for _, shape := range hubShapes {
		before := len(hubCalls(shape.want))
		text, _ := unbound(shape.old, shape.args)
		if strings.Contains(text, "session_unbound") || strings.Contains(text, "invalid_request") {
			t.Errorf("%s: %s", shape.old, text)
			continue
		}
		calls := hubCalls(shape.want)
		if len(calls) != before+1 {
			t.Errorf("%s did not reach the hub as %s: %s", shape.old, shape.want, text)
			continue
		}
		last := calls[len(calls)-1]
		if last["session_id"] != nil || last["_meta"].(map[string]any)[mcp.SessionMeta] != sessionA {
			t.Errorf("%s as %s lost its caller: %+v", shape.old, shape.want, last)
		}
	}
	// An old delegate waits for the answer only when it asks to (wait_s).
	waits := len(hubCalls("wait_for"))
	if text, isError := unbound("delegate", map[string]any{"session_id": sessionA, "to": "@danilo", "title": "Fix", "body": "Please"}); isError || !strings.Contains(text, `"sent"`) || len(hubCalls("wait_for")) != waits {
		t.Fatalf("delegate without wait_s: %s", text)
	}
	if text, isError := unbound("delegate", map[string]any{"session_id": sessionA, "to": "@danilo", "title": "Fix", "body": "Please", "wait_s": 30}); isError || !strings.Contains(text, "fixture answer") {
		t.Fatalf("delegate with wait_s: %s", text)
	}
	if last := hubCalls("wait_for")[waits]; last["timeout_s"] != float64(30) {
		t.Fatalf("delegate waited %+v", last)
	}
	for _, removed := range hubCalls("claim_area") {
		if removed["mode"] != "exclusive" || removed["project"] != "site" {
			t.Errorf("task claim mapped to %+v", removed)
		}
	}

	// The old hub poll of the extension: read with an empty cursor, then
	// acknowledge with the page's cursor.
	text, isError = unbound("read", map[string]any{"session_id": sessionA, "cursor": "", "company": "lumen"})
	var hubPage struct {
		Items  []map[string]any
		Cursor string
	}
	_ = json.Unmarshal([]byte(text), &hubPage)
	if isError || hubPage.Cursor == "" {
		t.Fatalf("read: %s", text)
	}
	if text, isError := unbound("acknowledge", map[string]any{"session_id": sessionA, "cursor": hubPage.Cursor, "company": "lumen"}); isError {
		t.Fatalf("acknowledge: %s", text)
	}
	reads := hubCalls("read_inbox")
	if last := reads[len(reads)-1]; last["cursor"] != "fixture-cursor" {
		t.Fatalf("acknowledge did not hand the hub its cursor: %+v", last)
	}
	// A raw hub cursor from before the update is still a receipt.
	if text, isError := unbound("acknowledge", map[string]any{"session_id": sessionA, "cursor": "fixture-cursor"}); isError {
		t.Fatalf("acknowledge raw: %s", text)
	}
	reads = hubCalls("read_inbox")
	if last := reads[len(reads)-1]; last["cursor"] != "fixture-cursor" {
		t.Fatalf("a raw cursor was not passed on: %+v", last)
	}

	// A session the caller cannot be, or none at all.
	if text, _ := unbound("local_send", map[string]any{"from_session_id": "01000000-0000-4000-8000-0000000000ff", "to_session_id": sessionB, "body": "x"}); !strings.Contains(text, "session_closed") {
		t.Fatalf("unknown session: %s", text)
	}
	if text, _ := unbound("local_send", map[string]any{"to_session_id": sessionB, "body": "x"}); !strings.Contains(text, "session_unbound") {
		t.Fatalf("no session: %s", text)
	}
	// A bound connection may use an old name only for its own session.
	var envelope json.RawMessage
	if err := c.Do(ctx, "POST", "/mcp?session="+sessionA, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "local_list", "arguments": map[string]any{"session_id": sessionB}}}, &envelope); err != nil {
		t.Fatal(err)
	}
	if text, _ := toolText(t, envelope); !strings.Contains(text, "not_your_session") {
		t.Fatalf("bound old call for another session: %s", text)
	}
	// Removed tools say so.
	if text, isError := unbound("fetch", map[string]any{"session_id": sessionA, "id": "x"}); !isError || !strings.Contains(text, "removed") {
		t.Fatalf("fetch: %s", text)
	}

	// The extension's models see the current tools, each taking session_id
	// (its prompt says to pass it), and calls by the new names work.
	var list struct {
		Result struct {
			Tools []struct {
				Name        string
				InputSchema map[string]any
			}
		}
	}
	if err := c.Do(ctx, "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, &list); err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Result.Tools {
		if !mcp.Known(tool.Name) || slices.Contains(mcp.AliasNames(), tool.Name) {
			t.Errorf("unbound list shows %s", tool.Name)
		}
		if tool.InputSchema["properties"].(map[string]any)["session_id"] == nil {
			t.Errorf("unbound %s takes no session_id", tool.Name)
		}
	}
	text, isError = unbound("send_message", map[string]any{"session_id": sessionA, "to": sessionB, "body": "new name, old extension"})
	if isError {
		t.Fatalf("send_message with session_id: %s", text)
	}
	if text, _ := unbound("send_message", map[string]any{"to": sessionB, "body": "x"}); !strings.Contains(text, "session_unbound") {
		t.Fatalf("unbound without session_id: %s", text)
	}

	// Every hit is counted per old name, in mm status --json too.
	var report struct {
		Names map[string]struct{ Hits int }
	}
	sessionCall(t, c, "GET", "/v1/mcp/aliases", nil, &report)
	want := map[string]int{"local_send": 4, "local_read": 2, "local_list": 2, "task": 3, "read": 2, "acknowledge": 2, "fetch": 1, "who": 1}
	for name, n := range want {
		if report.Names[name].Hits != n {
			t.Errorf("hits for %s = %d, want %d", name, report.Names[name].Hits, n)
		}
	}
	if report.Names["session_id (unbound /mcp)"].Hits != 1 {
		t.Errorf("unbound session_id hits = %d", report.Names["session_id (unbound /mcp)"].Hits)
	}
	if _, ok := report.Names["space_work_list"]; !ok {
		t.Error("an unused old name is not reported with zero hits")
	}
}
