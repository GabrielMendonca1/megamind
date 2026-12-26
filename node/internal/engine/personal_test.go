package engine

import (
	"context"
	"megamind/node/internal/mcp"
	"os"
	"strings"
	"testing"
	"time"
)

// mm reports personal sessions (no company) to the site, never company ones,
// and runs the owner's commands from the personal queue.
func TestPersonalReportAndOwnerCommands(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	ctx := context.Background()
	if err := h.e.SetHome(ctx, site.URL); err != nil {
		t.Fatal(err)
	}
	personal := mcp.NewUUID()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: personal, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid(), Label: "pessoal · teste"}); err != nil {
		t.Fatal(err)
	}
	company := openMappedSession(t, h)
	runDaemon(t, h)
	var report map[string]any
	eventually(t, "personal report", func() bool {
		site.Lock(func() {
			for _, r := range site.PersonalReports {
				report = r
			}
		})
		return report != nil && len(report["sessions"].([]any)) == 1
	})
	got := report["sessions"].([]any)[0].(map[string]any)
	if got["session_id"] != personal || got["harness"] != "pi" || strings.Contains(strings.ToLower(report["label"].(string)), "error") {
		t.Fatalf("report: %v", report)
	}
	for _, s := range report["sessions"].([]any) {
		if s.(map[string]any)["session_id"] == company {
			t.Fatal("a company session was reported as personal")
		}
	}
	site.Lock(func() {
		site.PersonalQueue = []map[string]any{
			{"id": "cmd-send", "kind": "send", "session_id": personal, "args": map[string]any{"text": "olá do Duet"}},
			{"id": "cmd-company", "kind": "send", "session_id": company, "args": map[string]any{"text": "x"}},
		}
	})
	results := map[string]map[string]any{}
	eventually(t, "personal results", func() bool {
		site.Lock(func() {
			for k, v := range site.PersonalResults {
				results[k] = v
			}
		})
		return len(results) == 2
	})
	if results["cmd-send"]["ok"] != true || results["cmd-company"]["ok"] != false || results["cmd-company"]["error"] != "not_personal" {
		t.Fatalf("results: %v", results)
	}
	page, err := h.e.LocalInbox(ctx, personal, "", 0)
	if err != nil || len(page.Items) != 1 || page.Items[0].Body != "olá do Duet" || page.Items[0].Steer == nil || !strings.Contains(page.Items[0].Label, "from you (the owner)") {
		t.Fatalf("owner message: %+v %v", page, err)
	}
}

// A personal session that ends its turn is reported at once (MCP Events
// turn_finished), not at the next periodic report.
func TestPersonalTurnEndReportedAtOnce(t *testing.T) {
	site := newSite(t)
	h := newHarness(t, site, accA)
	h.login()
	ctx := context.Background()
	if err := h.e.SetHome(ctx, site.URL); err != nil {
		t.Fatal(err)
	}
	personal := mcp.NewUUID()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: personal, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid(), Label: "pessoal · teste"}); err != nil {
		t.Fatal(err)
	}
	runDaemon(t, h)
	busy := func(want bool) func() bool {
		return func() bool {
			ok := false
			site.Lock(func() {
				for _, r := range site.PersonalReports {
					for _, s := range r["sessions"].([]any) {
						if s := s.(map[string]any); s["session_id"] == personal && s["busy"] == want {
							ok = true
						}
					}
				}
			})
			return ok
		}
	}
	eventually(t, "first report", busy(false))
	yes, no := true, false
	if err := h.e.HeartbeatSession(ctx, personal, SessionHeartbeat{Busy: &yes}); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	eventually(t, "busy reported", busy(true))
	if err := h.e.HeartbeatSession(ctx, personal, SessionHeartbeat{Busy: &no}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "idle reported", busy(false))
	if time.Since(began) >= personalReportEvery {
		t.Fatalf("turn end took %v, the periodic interval", time.Since(began))
	}
}
