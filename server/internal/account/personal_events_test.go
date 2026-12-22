package account

import (
	"strconv"
	"testing"
	"time"
)

const sessionB = "01a27f30-61e9-739e-b2aa-0f82665c296c"

type eventPage struct {
	Events    []personalEventItem `json:"events"`
	Cursor    int64               `json:"cursor"`
	Truncated bool                `json:"truncated"`
	More      bool                `json:"more"`
}

func eventLabels(p eventPage) []string {
	out := []string{}
	for _, e := range p.Events {
		out = append(out, e.Kind+":"+e.Data["state"].(string)+":"+e.Data["session_id"].(string)[34:])
	}
	return out
}

func sameLabels(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestPersonalEventsFollowReports(t *testing.T) {
	f := newFixture(t)
	withBroker(t, f)
	owner := f.signIn(t, "gabriel@example.com")
	other := f.signIn(t, "partner@example.com")
	mm := access(f.authenticate(t, owner, appClient, loopback))
	partner := access(f.authenticate(t, other, appClient, loopback))
	duet := access(f.authenticate(t, owner, brokerClient, brokerCallback))
	read := func(token, query string) eventPage {
		t.Helper()
		w := f.api("GET", "/me/personal/events"+query, token, "")
		status(t, w, 200)
		return parse[eventPage](t, w)
	}
	start := read(duet, "")
	if len(start.Events) != 0 {
		t.Fatalf("%+v", start)
	}
	put := func(sessions ...map[string]any) {
		t.Helper()
		status(t, f.api("PUT", "/me/personal/devices/mac-device-01", mm, report("Mac do Gabriel", sessions...)), 200)
	}
	a := func(busy bool) map[string]any {
		return map[string]any{"session_id": sessionA, "harness": "pi", "label": "agent", "cwd": "/Users/g/Projects/agent", "state": "idle", "busy": busy}
	}
	b := map[string]any{"session_id": sessionB, "harness": "claude", "label": "notes", "state": "idle"}
	put(a(true))
	put(a(true), b)
	put(a(false), b) // turn finished
	put(a(false))    // b closed
	page := read(duet, "?after="+strconv.FormatInt(start.Cursor, 10))
	sameLabels(t, eventLabels(page), "session.status:opened:6b", "session.status:opened:6c", "session.turn_finished:idle:6b", "session.status:closed:6c")
	for _, e := range page.Events {
		if _, ok := e.Data["cwd"]; ok {
			t.Fatal("cwd in an event payload")
		}
	}
	// Another account reads nothing, and its cursor still advances.
	theirs := read(partner, "?after="+strconv.FormatInt(start.Cursor, 10))
	if len(theirs.Events) != 0 || theirs.Cursor < page.Cursor {
		t.Fatalf("%+v", theirs)
	}
	// Limit pages in order.
	first := read(duet, "?limit=1&after="+strconv.FormatInt(start.Cursor, 10))
	if len(first.Events) != 1 || !first.More || first.Events[0].Seq != page.Events[0].Seq {
		t.Fatalf("%+v", first)
	}
	// A computer that stops reporting: its sessions are lost, then resumed.
	f.clock.Add(personalOnline + 5)
	lost := read(duet, "?after="+strconv.FormatInt(page.Cursor, 10))
	sameLabels(t, eventLabels(lost), "session.status:lost:6b")
	if again := read(duet, "?after="+strconv.FormatInt(lost.Cursor, 10)); len(again.Events) != 0 {
		t.Fatalf("lost twice: %+v", again)
	}
	put(a(false))
	sameLabels(t, eventLabels(read(duet, "?after="+strconv.FormatInt(lost.Cursor, 10))), "session.status:resumed:6b")

	// A held read returns when the report lands.
	cur := read(duet, "").Cursor
	done := make(chan eventPage)
	go func() {
		w := f.api("GET", "/me/personal/events?wait=10&after="+strconv.FormatInt(cur, 10), duet, "")
		done <- parse[eventPage](t, w)
	}()
	time.Sleep(100 * time.Millisecond)
	put(a(true))
	put(a(false))
	select {
	case got := <-done:
		if len(got.Events) == 0 {
			t.Fatalf("%+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("held read did not return")
	}
	// A cursor behind pruned rows is truncated.
	exec(f.s.db, `UPDATE personal_events_meta SET pruned_through=?`, cur+1)
	if p := read(duet, "?after="+strconv.FormatInt(start.Cursor, 10)); !p.Truncated {
		t.Fatalf("%+v", p)
	}
}
