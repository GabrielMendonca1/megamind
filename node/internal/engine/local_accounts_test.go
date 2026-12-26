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

// Local sessions of different accounts on one computer: a session binds to
// the active account when it opens (sessionRouting), so each test switches
// the active account before opening the sessions of the other one.

func setActive(h *harness, account string) {
	h.e.mu.Lock()
	h.e.st.Active = account
	h.e.mu.Unlock()
}

func openAs(t *testing.T, h *harness, account, id, cwd string) {
	t.Helper()
	setActive(h, account)
	if _, err := h.e.OpenSession(context.Background(), SessionOpen{ID: id, Harness: "pi", Cwd: cwd, PID: os.Getpid(), Label: "pi · " + account}); err != nil {
		t.Fatal(err)
	}
}

// Plain messages reach a live session of any account, labelled as coming
// from another account's session; a steer (queue or interrupt) only reaches
// a session of the same account, and a refused steer queues nothing.
func TestLocalSendAcrossAccounts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		target   string // account of the target; the sender is accA
		steer    *LocalSteer
		err      error
		otherTag bool
	}{
		{name: "same account message", target: accA},
		{name: "same account queue", target: accA, steer: &LocalSteer{Mode: "queue"}},
		{name: "same account interrupt", target: accA, steer: &LocalSteer{Mode: "interrupt"}},
		{name: "no account on either side", target: ""},
		{name: "other account message", target: accB, otherTag: true},
		{name: "other account queue", target: accB, steer: &LocalSteer{Mode: "queue"}, err: ErrNotYourSession},
		{name: "other account interrupt", target: accB, steer: &LocalSteer{Mode: "interrupt"}, err: ErrNotYourSession},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, newSite(t), accA)
			ctx := context.Background()
			from, to := mcp.NewUUID(), mcp.NewUUID()
			sender := accA
			if tc.target == "" {
				sender = ""
			}
			openAs(t, h, sender, from, t.TempDir())
			openAs(t, h, tc.target, to, t.TempDir())
			sent, err := h.e.SendLocal(ctx, LocalSend{From: from, To: to, Body: "hello", Steer: tc.steer})
			if !errors.Is(err, tc.err) {
				t.Fatalf("err %v, want %v", err, tc.err)
			}
			page, err2 := h.e.LocalInbox(ctx, to, "", 0)
			if err2 != nil {
				t.Fatal(err2)
			}
			if tc.err != nil {
				if len(page.Items) != 0 || sent.ID != "" {
					t.Fatalf("refused steer queued %+v (%+v)", page.Items, sent)
				}
				return
			}
			if len(page.Items) != 1 || page.Items[0].ID != sent.ID || page.Items[0].OtherAccount != tc.otherTag {
				t.Fatalf("inbox %+v", page.Items)
			}
			label := page.Items[0].Label
			if !strings.HasPrefix(label, "[megamind] local message from session pi · ") || strings.Contains(label, "another account") != tc.otherTag {
				t.Fatalf("label %q", label)
			}
			if (tc.steer == nil) != (page.Items[0].Steer == nil) {
				t.Fatalf("steer %+v", page.Items[0].Steer)
			}
			// The delivery path (mm's own Agent extension) shows the same label.
			delivery, err := h.e.Deliver(ctx, to, 0, false, false)
			if err != nil || len(delivery.Items) != 1 || delivery.Items[0].Label != label {
				t.Fatalf("delivery %+v %v", delivery, err)
			}
		})
	}
}

// Sending to an ended session: its heir is a live session of the same
// account; without one mm opens a session in its folder. A sender of another
// account is refused: no heir, no session opened there.
func TestLocalSendEndedSessionAcrossAccounts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sender string   // the ended session was accA's
		heirs  []string // accounts of live sessions in the ended session's folder
		want   string   // "heir", "opening" or "refused"
	}{
		{name: "same account opens", sender: accA, want: "opening"},
		{name: "same account heir", sender: accA, heirs: []string{accA}, want: "heir"},
		{name: "heir of another account is skipped", sender: accA, heirs: []string{accB}, want: "opening"},
		{name: "same account heir among both", sender: accA, heirs: []string{accB, accA}, want: "heir"},
		{name: "other account refused", sender: accB, want: "refused"},
		{name: "other account never reaches the heir", sender: accB, heirs: []string{accA}, want: "refused"},
		{name: "other account never reaches its own account's session there", sender: accB, heirs: []string{accB}, want: "refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, newSite(t), accA)
			ctx := context.Background()
			shared := t.TempDir()
			target, from := mcp.NewUUID(), mcp.NewUUID()
			openAs(t, h, accA, target, shared)
			if err := h.e.CloseSession(ctx, target); err != nil {
				t.Fatal(err)
			}
			var heirs []string
			heirOf := map[string]string{}
			for _, account := range tc.heirs {
				id := mcp.NewUUID()
				openAs(t, h, account, id, shared)
				heirs = append(heirs, id)
				heirOf[id] = account
			}
			openAs(t, h, tc.sender, from, t.TempDir())
			sent, err := h.e.SendLocal(ctx, LocalSend{From: from, To: target, Body: "for you"})
			launches := h.launch.all()
			switch tc.want {
			case "refused":
				if !errors.Is(err, ErrNotYourSession) || len(launches) != 0 {
					t.Fatalf("%+v %v, launches %+v", sent, err, launches)
				}
			case "opening":
				if err != nil || sent.State != "opening" || len(launches) != 1 {
					t.Fatalf("%+v %v, launches %+v", sent, err, launches)
				}
			case "heir":
				if err != nil || heirOf[sent.To] != tc.sender || len(launches) != 0 {
					t.Fatalf("%+v %v (heirs %v), launches %+v", sent, err, heirOf, launches)
				}
			}
			for _, id := range heirs {
				page, _ := h.e.LocalInbox(ctx, id, "", 0)
				if want := map[bool]int{true: 1}[id == sent.To]; len(page.Items) != want {
					t.Fatalf("session of %s got %+v", heirOf[id], page.Items)
				}
			}
		})
	}
}

// local_transcript only reads a session of the same account.
func TestLocalTranscriptAcrossAccounts(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		err          error
	}{
		{"same account", accA, nil},
		{"other account", accB, ErrNotYourSession},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, newSite(t), accA)
			ctx := context.Background()
			from, to := mcp.NewUUID(), mcp.NewUUID()
			openAs(t, h, accA, from, t.TempDir())
			openAs(t, h, tc.target, to, t.TempDir())
			if err := h.e.PublishTranscript(ctx, to, []TranscriptTurn{{Role: "user", At: time.Now(), Text: "private plan"}}); err != nil {
				t.Fatal(err)
			}
			out, err := h.e.LocalTranscript(ctx, LocalTranscriptRequest{From: from, To: to, MaxChars: 1000})
			if !errors.Is(err, tc.err) || (tc.err == nil) != strings.Contains(out.Text, "private plan") {
				t.Fatalf("%+v %v", out, err)
			}
		})
	}
}

// stop_session (CloseLocalSession with a caller) is refused for a session of
// another account, even for its origin; the person (no caller) still closes.
func TestLocalStopAcrossAccounts(t *testing.T) {
	for _, tc := range []struct {
		name          string
		child, caller string // accounts; the origin is always accA
		origin        bool   // the caller is the child's origin
		person        bool   // the Desktop close button (no caller)
		err           error
	}{
		{name: "origin same account", child: accA, caller: accA, origin: true},
		{name: "not the origin same account", child: accA, caller: accA, err: ErrNotYourChild},
		{name: "origin, child bound to another account", child: accB, caller: accA, origin: true, err: ErrNotYourSession},
		{name: "caller of another account", child: accA, caller: accB, err: ErrNotYourSession},
		{name: "the person closes any account's session", child: accB, person: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, desk, _ := lineageHarness(t)
			ctx := context.Background()
			origin := mcp.NewUUID()
			openAs(t, h, accA, origin, t.TempDir())
			setActive(h, tc.child)
			child, _ := startChild(t, h, desk, origin, "work")
			caller := origin
			if !tc.origin {
				caller = mcp.NewUUID()
				openAs(t, h, tc.caller, caller, t.TempDir())
			}
			if tc.person {
				caller = ""
			}
			_, err := h.e.CloseLocalSession(ctx, child, caller)
			if !errors.Is(err, tc.err) {
				t.Fatalf("err %v, want %v", err, tc.err)
			}
			if _, open := sessionView(h, child); open != (tc.err != nil) {
				t.Fatalf("child open %v after %v", open, err)
			}
		})
	}
}

// A list read for a session marks the sessions of another account, so mm's
// label and prefix resolution can skip them.
func TestLocalSessionListMarksOtherAccounts(t *testing.T) {
	h := newHarness(t, newSite(t), accA)
	ctx := context.Background()
	mine, same, other := mcp.NewUUID(), mcp.NewUUID(), mcp.NewUUID()
	openAs(t, h, accA, mine, t.TempDir())
	openAs(t, h, accA, same, t.TempDir())
	openAs(t, h, accB, other, t.TempDir())
	list, err := h.e.LocalSessionListFor(ctx, mine)
	if err != nil {
		t.Fatal(err)
	}
	marked := map[string]bool{}
	for _, s := range list.Items {
		marked[s.ID] = s.OtherAccount
	}
	if len(marked) != 3 || marked[mine] || marked[same] || !marked[other] {
		t.Fatalf("marks %v", marked)
	}
	for _, s := range h.e.LocalSessionList().Items {
		if s.OtherAccount {
			t.Fatalf("unmarked list marks %s", s.ID)
		}
	}
	if _, err := h.e.LocalSessionListFor(ctx, mcp.NewUUID()); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("unknown viewer: %v", err)
	}
}
