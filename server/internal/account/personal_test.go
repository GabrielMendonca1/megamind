package account

import (
	"strings"
	"sync"
	"testing"
	"time"
)

const sessionA = "01a27f30-61e9-739e-b2aa-0f82665c296b"

func report(label string, sessions ...map[string]any) string {
	return jsonText(map[string]any{"label": label, "sessions": sessions})
}

func TestPersonalAreaIsolatedAndControlledByOwner(t *testing.T) {
	f := newFixture(t)
	owner := f.signIn(t, "gabriel@example.com")
	other := f.signIn(t, "partner@example.com")
	mm := access(f.authenticate(t, owner, appClient, loopback))
	partner := access(f.authenticate(t, other, appClient, loopback))

	status(t, f.api("PUT", "/me/personal/devices/mac-device-01", mm, report("Mac do Gabriel", map[string]any{
		"session_id": sessionA, "harness": "pi", "label": "megamind", "cwd": "/Users/g/Projects/megamind", "state": "idle"})), 200)

	type listing struct {
		Devices  []personalDevice  `json:"devices"`
		Sessions []personalSession `json:"sessions"`
	}
	mine := parse[listing](t, f.api("GET", "/me/personal", mm, ""))
	if len(mine.Devices) != 1 || !mine.Devices[0].Online || len(mine.Sessions) != 1 || mine.Sessions[0].Cwd != "/Users/g/Projects/megamind" {
		t.Fatalf("%+v", mine)
	}
	theirs := parse[listing](t, f.api("GET", "/me/personal", partner, ""))
	if len(theirs.Devices) != 0 || len(theirs.Sessions) != 0 {
		t.Fatalf("partner sees personal sessions: %+v", theirs)
	}
	errorCode(t, f.api("POST", "/me/personal/commands", partner, `{"kind":"read","session_id":"`+sessionA+`"}`), 404, "unknown_session")
	status(t, f.api("GET", "/me/personal/devices/mac-device-01/commands", partner, ""), 200) // their own empty queue

	// The owner reads a session; mm takes and answers.
	var wg sync.WaitGroup
	wg.Go(func() {
		took := f.api("GET", "/me/personal/devices/mac-device-01/commands?wait=5", mm, "")
		status(t, took, 200)
		cmds := parse[struct{ Commands []personalCommand }](t, took).Commands
		if len(cmds) != 1 || cmds[0].Kind != "read" || cmds[0].Session != sessionA {
			t.Errorf("%+v", cmds)
			return
		}
		// Another account cannot answer it.
		if w := f.api("POST", "/me/personal/commands/"+cmds[0].ID+"/result", partner, `{"ok":true}`); w.Code != 404 {
			t.Errorf("partner answered: %d", w.Code)
		}
		status(t, f.api("POST", "/me/personal/commands/"+cmds[0].ID+"/result", mm, `{"ok":true,"result":{"transcript":[{"role":"user","text":"oi"}]}}`), 204)
	})
	// lint:testclock the call is waiting by now; one that is not yet still gets its answer
	time.Sleep(50 * time.Millisecond)
	done := f.api("POST", "/me/personal/commands?wait=5", mm, `{"kind":"read","session_id":"`+sessionA+`","args":{"limit":5}}`)
	wg.Wait()
	status(t, done, 200)
	c := parse[personalCommand](t, done)
	if c.State != "done" || !strings.Contains(string(c.Result), `"oi"`) {
		t.Fatalf("%+v", c)
	}
	if w := f.api("GET", "/me/personal/commands/"+c.ID, partner, ""); w.Code != 404 {
		t.Fatalf("partner reads the result: %d", w.Code)
	}

	// A start without a device uses the only computer online.
	queued := f.api("POST", "/me/personal/commands", mm, `{"kind":"start","args":{"cwd":"/Users/g/Projects/agent"}}`)
	status(t, queued, 202)
	if q := parse[personalCommand](t, queued); q.Device != "mac-device-01" || q.State != "queued" {
		t.Fatalf("%+v", q)
	}
	// The computer's spaces: a device command, never tied to a session.
	spaces := f.api("POST", "/me/personal/commands", mm, `{"kind":"spaces"}`)
	status(t, spaces, 202)
	if q := parse[personalCommand](t, spaces); q.Device != "mac-device-01" || q.Kind != "spaces" {
		t.Fatalf("%+v", q)
	}
	status(t, f.api("POST", "/me/personal/commands", mm, `{"kind":"space","args":{"op":"rename","space":"s1","name":"Go Live 2"}}`), 202)
	errorCode(t, f.api("POST", "/me/personal/commands", mm, `{"kind":"space","session_id":"`+sessionA+`","args":{"op":"delete","space":"s1"}}`), 400, "invalid_request")
	// Offline computers take no commands.
	f.clock.Add(personalOnline + 1)
	errorCode(t, f.api("POST", "/me/personal/commands", mm, `{"kind":"stop","session_id":"`+sessionA+`"}`), 409, "device_offline")
	after := parse[listing](t, f.api("GET", "/me/personal", mm, ""))
	if after.Devices[0].Online || after.Sessions[0].State != "unknown" {
		t.Fatalf("%+v", after)
	}
	// Forgetting the computer drops its sessions.
	status(t, f.api("DELETE", "/me/personal/devices/mac-device-01", mm, ""), 204)
	if gone := parse[listing](t, f.api("GET", "/me/personal", mm, "")); len(gone.Sessions) != 0 {
		t.Fatalf("%+v", gone)
	}
}

func TestPersonalValidation(t *testing.T) {
	f := newFixture(t)
	owner := f.signIn(t, "gabriel@example.com")
	mm := access(f.authenticate(t, owner, appClient, loopback))
	for _, body := range []string{
		report(""),
		report("Mac", map[string]any{"session_id": "nope", "harness": "pi", "label": "x", "cwd": "/", "state": "idle"}),
		report("Mac", map[string]any{"session_id": sessionA, "harness": "pi", "label": "x\n", "cwd": "/", "state": "idle"}),
	} {
		status(t, f.api("PUT", "/me/personal/devices/mac-device-01", mm, body), 400)
	}
	status(t, f.api("PUT", "/me/personal/devices/x", mm, report("Mac")), 400)
	status(t, f.api("POST", "/me/personal/commands", mm, `{"kind":"exec","session_id":"`+sessionA+`"}`), 400)
}
