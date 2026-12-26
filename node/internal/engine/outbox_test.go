package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"megamind/node/internal/mcp"
	"megamind/node/internal/paths"
)

func TestOutboxPersistsAcrossRestart(t *testing.T) {
	layout := paths.New(filepath.Join(t.TempDir(), ".config", "megamind"))
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	opt := Options{Layout: layout, Hostname: "test-host", Logf: t.Logf, Now: func() time.Time { return now }}
	e, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	past := now.Add(-time.Minute)
	call := mcp.CallParams{Name: "reply", Arguments: map[string]json.RawMessage{"id": json.RawMessage(`"req_1"`), "status": json.RawMessage(`"done"`), "result": json.RawMessage(`"ok"`)}}
	e.outbox.items = map[string]*outboxEntry{
		"out_due":  {Item: OutboxItem{ID: "out_due", Company: "omni", RequestID: "req_1", Status: "done", Result: "ok", SendAt: &past, CreatedAt: past}, Account: "acc_1", Call: call},
		"out_held": {Item: OutboxItem{ID: "out_held", Company: "arca", RequestID: "req_2", Status: "failed", Result: "no", CreatedAt: past}, Account: "acc_1", Call: call},
		"out_gone": {Item: OutboxItem{ID: "out_gone", Company: "arca", RequestID: "req_3", Status: "done", Result: "x", CreatedAt: past}, Account: "acc_1", Call: call},
	}
	e.outbox.mu.Lock()
	e.saveOutboxLocked()
	e.outbox.mu.Unlock()
	if got := e.outboxFor("acc_2"); len(got.Items) != 0 {
		t.Fatal("another account saw private drafts")
	}
	if got := e.outboxFor("acc_1"); len(got.Items) != 3 {
		t.Fatal("missing own drafts")
	}
	if err := e.DiscardOutbox("out_gone"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(layout.State, "outbox.json"))
	// Windows has no Unix permission bits; fsx applies its own ACL there.
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("outbox file: %v %v", info, err)
	}

	restarted, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	restarted.restoreOutbox()
	defer restarted.stopOutboxTimers()
	v := restarted.Outbox()
	if len(v.Items) != 2 {
		t.Fatalf("restored %+v", v.Items)
	}
	byID := map[string]OutboxItem{}
	for _, it := range v.Items {
		byID[it.ID] = it
	}
	due, held := byID["out_due"], byID["out_held"]
	if due.SendAt == nil || due.SendAt.Before(now.Add(outboxRestoreDelay)) || due.Result != "ok" {
		t.Fatalf("overdue draft not re-armed after a grace delay: %+v", due)
	}
	if held.SendAt != nil || held.Status != "failed" {
		t.Fatalf("held draft must stay held: %+v", held)
	}
	restarted.outbox.mu.Lock()
	args := restarted.outbox.items["out_due"].Call.Arguments
	restarted.outbox.mu.Unlock()
	if string(args["id"]) != `"req_1"` {
		t.Fatalf("call not restored: %s", args)
	}

	// Turning auto off before a restart keeps every draft held.
	if _, err := restarted.SetOutboxAuto(false); err != nil {
		t.Fatal(err)
	}
	again, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	again.restoreOutbox()
	defer again.stopOutboxTimers()
	for _, it := range again.Outbox().Items {
		if it.SendAt != nil {
			t.Fatalf("auto off must restore held: %+v", it)
		}
	}
}
