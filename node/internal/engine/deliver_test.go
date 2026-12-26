package engine

import (
	"context"
	"errors"
	"megamind/node/internal/mcp"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDeliverLabelsOnceAndAcksAfterContext(t *testing.T) {
	h := newHarness(t, newSite(t), accA)
	ctx := context.Background()
	from, to := mcp.NewUUID(), mcp.NewUUID()
	for _, id := range []string{from, to} {
		if _, err := h.e.OpenSession(ctx, SessionOpen{ID: id, Harness: "claude-code", Cwd: t.TempDir(), PID: os.Getpid(), Label: "claude-code · tester"}); err != nil {
			t.Fatal(err)
		}
	}
	// A waiter wakes when the message arrives.
	got := make(chan Delivery, 1)
	go func() {
		d, err := h.e.Deliver(ctx, to, 5*time.Second, true, false)
		if err != nil {
			t.Error(err)
		}
		got <- d
	}()
	time.Sleep(100 * time.Millisecond)
	if _, err := h.e.SendLocal(ctx, LocalSend{From: from, To: to, Body: "hello", Ask: true}); err != nil {
		t.Fatal(err)
	}
	d := <-got
	if len(d.Items) != 1 || d.Token == "" || !strings.HasPrefix(d.Items[0].Text, "[megamind] local message from session claude-code · tester") || !strings.Contains(d.Items[0].Label, "reply awaited") {
		t.Fatalf("%+v", d)
	}
	// Outstanding: nobody else gets it.
	if again, _ := h.e.Deliver(ctx, to, 0, false, false); len(again.Items) != 0 {
		t.Fatalf("delivered twice: %+v", again)
	}
	if err := h.e.AckDelivery(ctx, to, d.Token); err != nil {
		t.Fatal(err)
	}
	if after, _ := h.e.Deliver(ctx, to, 0, false, false); len(after.Items) != 0 {
		t.Fatalf("after ack: %+v", after)
	}
	page, _ := h.e.LocalInbox(ctx, to, "", 0)
	if len(page.Items) != 0 {
		t.Fatal("local inbox not acknowledged")
	}
}

func TestDeliverRedeliversUnacknowledgedAndSupersedesWaiters(t *testing.T) {
	h := newHarness(t, newSite(t), accA)
	ctx := context.Background()
	from, to := mcp.NewUUID(), mcp.NewUUID()
	for _, id := range []string{from, to} {
		if _, err := h.e.OpenSession(ctx, SessionOpen{ID: id, Harness: "codex", Cwd: t.TempDir(), PID: os.Getpid()}); err != nil {
			t.Fatal(err)
		}
	}
	old := make(chan error, 1)
	go func() { _, err := h.e.Deliver(ctx, to, 5*time.Second, true, false); old <- err }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.e.delivery.mu.Lock()
		registered := h.e.delivery.of(to).waiter != 0
		h.e.delivery.mu.Unlock()
		if registered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("older waiter did not register")
		}
		time.Sleep(time.Millisecond)
	}
	// The new waiter owns the first delivery. A concurrent poll could otherwise
	// consume the simulated retry before the assertion, especially on Windows.
	first := make(chan Delivery, 1)
	go func() {
		d, err := h.e.Deliver(ctx, to, 5*time.Second, true, false)
		if err != nil {
			t.Errorf("new waiter: %v", err)
		}
		first <- d
	}()
	if err := <-old; !errors.Is(err, ErrDeliverySuperseded) {
		t.Fatalf("older waiter: %v", err)
	}
	if _, err := h.e.SendLocal(ctx, LocalSend{From: from, To: to, Body: "x"}); err != nil {
		t.Fatal(err)
	}
	d := <-first
	if len(d.Items) != 1 {
		t.Fatalf("%+v", d)
	}
	h.e.delivery.mu.Lock()
	h.e.delivery.of(to).pending.until = time.Now().Add(-time.Second) // lease ran out, never acknowledged
	h.e.delivery.mu.Unlock()
	if again, _ := h.e.Deliver(ctx, to, 0, false, false); len(again.Items) != 1 || again.Items[0].ID != d.Items[0].ID {
		t.Fatalf("not handed out again: %+v", again)
	}
}

func TestAttachSharesSessionByClientProcess(t *testing.T) {
	h := newHarness(t, newSite(t), accA)
	ctx := context.Background()
	server := mcp.NewUUID()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: server, Harness: "codex", Cwd: t.TempDir(), PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	got, err := h.e.AttachSession(ctx, SessionAttach{ID: mcp.NewUUID(), Harness: "codex", Cwd: t.TempDir(), PID: os.Getpid()})
	if err != nil || got.ID != server {
		t.Fatalf("hook did not attach to the MCP session: %v %+v", err, got)
	}
	other, err := h.e.AttachSession(ctx, SessionAttach{Harness: "gemini", Cwd: t.TempDir(), PID: os.Getpid()})
	if err != nil || other.ID == server {
		t.Fatalf("another client shared it: %v %+v", err, other)
	}
}
