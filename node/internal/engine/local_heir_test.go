package engine

import (
	"context"
	"errors"
	"megamind/node/internal/mcp"
	"os"
	"strings"
	"testing"
)

// T1–T3: local_send reaches exactly the session; once it ended, its heir in
// the same project (here: folder), never a session elsewhere.
func TestLocalSendEndedSessionGoesToHeirInSameProject(t *testing.T) {
	h := newHarness(t, newSite(t), accA)
	ctx := context.Background()
	from, target, heir, other := mcp.NewUUID(), mcp.NewUUID(), mcp.NewUUID(), mcp.NewUUID()
	shared, elsewhere := t.TempDir(), t.TempDir()
	open := func(id, cwd string) {
		if _, err := h.e.OpenSession(ctx, SessionOpen{ID: id, Harness: "pi", Cwd: cwd, PID: os.Getpid(), Label: "pi · tester"}); err != nil {
			t.Fatal(err)
		}
	}
	open(from, t.TempDir())
	open(target, shared)
	open(other, elsewhere)
	// T1: alive, exactly that session.
	sent, err := h.e.SendLocal(ctx, LocalSend{From: from, To: target, Body: "one"})
	if err != nil || sent.To != "" {
		t.Fatalf("%+v %v", sent, err)
	}
	if err := h.e.CloseSession(ctx, target); err != nil {
		t.Fatal(err)
	}
	// T3: ended and nobody in its project: a session opens in its folder
	// (launchAgent) with the message as first prompt; never another folder.
	sent, err = h.e.SendLocal(ctx, LocalSend{From: from, To: target, Body: "two"})
	if err != nil || sent.State != "opening" || sent.Command == "" {
		t.Fatalf("%+v %v", sent, err)
	}
	h.launch.mu.Lock()
	launches := append([]Launch(nil), h.launch.launches...)
	h.launch.mu.Unlock()
	if len(launches) != 1 || launches[0].OriginSession != from || !strings.HasSuffix(launches[0].Input, "\n\ntwo") || !strings.Contains(launches[0].Input, "[megamind] local message") {
		t.Fatalf("launches %+v", launches)
	}
	if want, _ := CanonicalFolder(shared); launches[0].Cwd != want {
		t.Fatalf("opened in %q, want %q", launches[0].Cwd, want)
	}
	// Unknown id: still not found.
	if _, err := h.e.SendLocal(ctx, LocalSend{From: from, To: mcp.NewUUID(), Body: "x"}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("want not found, got %v", err)
	}
	// T2: an heir in the same folder takes it.
	open(heir, shared)
	sent, err = h.e.SendLocal(ctx, LocalSend{From: from, To: target, Body: "three"})
	if err != nil || sent.To != heir {
		t.Fatalf("%+v %v", sent, err)
	}
	if page, _ := h.e.LocalInbox(ctx, heir, "", 0); len(page.Items) != 1 || page.Items[0].Body != "three" {
		t.Fatalf("heir inbox %+v", page)
	}
	if page, _ := h.e.LocalInbox(ctx, other, "", 0); len(page.Items) != 0 {
		t.Fatalf("other folder got %+v", page)
	}
}
