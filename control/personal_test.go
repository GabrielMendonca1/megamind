package main

import (
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const brokerCallback = "https://broker.example/megamind/oauth/site-callback"

func withBroker(t *testing.T) {
	t.Helper()
	t.Setenv("CONTROL_BROKER_REDIRECTS", brokerCallback)
	if err := loadBrokerRedirects(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { brokerRedirects = map[string]bool{} })
}

const sessionA = "01a27f30-61e9-739e-b2aa-0f82665c296b"

func report(label string, sessions ...map[string]any) string {
	return jsonText(map[string]any{"label": label, "sessions": sessions})
}

func TestPersonalAreaIsolatedAndControlledByOwner(t *testing.T) {
	withBroker(t)
	f := newFixture(t, nil)
	owner := f.signIn(t, "gabriel@example.com")
	other := f.signIn(t, "partner@example.com")
	mm := access(f.authenticate(t, owner, appClient, loopback))
	partner := access(f.authenticate(t, other, appClient, loopback))
	duet := f.authenticate(t, owner, brokerClient, brokerCallback)
	if duet["refresh_token"] == nil {
		t.Fatal("the broker connector gets no refresh token")
	}
	// The broker credential is not a general site credential.
	status(t, f.api("GET", "/me/companies", access(duet), ""), 401)

	status(t, f.api("PUT", "/me/personal/devices/mac-device-01", mm, report("Mac do Gabriel", map[string]any{
		"session_id": sessionA, "harness": "pi", "label": "megamind", "cwd": "/Users/g/Projects/megamind", "state": "idle"})), 200)
	// The broker cannot pose as the computer.
	status(t, f.api("PUT", "/me/personal/devices/mac-device-01", access(duet), report("x")), 401)

	type listing struct {
		Devices  []personalDevice  `json:"devices"`
		Sessions []personalSession `json:"sessions"`
	}
	mine := parse[listing](t, f.api("GET", "/me/personal", access(duet), ""))
	if len(mine.Devices) != 1 || !mine.Devices[0].Online || len(mine.Sessions) != 1 || mine.Sessions[0].Cwd != "/Users/g/Projects/megamind" {
		t.Fatalf("%+v", mine)
	}
	theirs := parse[listing](t, f.api("GET", "/me/personal", partner, ""))
	if len(theirs.Devices) != 0 || len(theirs.Sessions) != 0 {
		t.Fatalf("partner sees personal sessions: %+v", theirs)
	}
	errorCode(t, f.api("POST", "/me/personal/commands", partner, `{"kind":"read","session_id":"`+sessionA+`"}`), 404, "unknown_session")
	status(t, f.api("GET", "/me/personal/devices/mac-device-01/commands", partner, ""), 200) // their own empty queue

	// The owner (through the Duet) reads a session; mm takes and answers.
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
	time.Sleep(50 * time.Millisecond)
	done := f.api("POST", "/me/personal/commands?wait=5", access(duet), `{"kind":"read","session_id":"`+sessionA+`","args":{"limit":5}}`)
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
	queued := f.api("POST", "/me/personal/commands", access(duet), `{"kind":"start","args":{"cwd":"/Users/g/Projects/agent"}}`)
	status(t, queued, 202)
	if q := parse[personalCommand](t, queued); q.Device != "mac-device-01" || q.State != "queued" {
		t.Fatalf("%+v", q)
	}
	// The computer's spaces: a device command, never tied to a session.
	spaces := f.api("POST", "/me/personal/commands", access(duet), `{"kind":"spaces"}`)
	status(t, spaces, 202)
	if q := parse[personalCommand](t, spaces); q.Device != "mac-device-01" || q.Kind != "spaces" {
		t.Fatalf("%+v", q)
	}
	status(t, f.api("POST", "/me/personal/commands", access(duet), `{"kind":"space","args":{"op":"rename","space":"s1","name":"Go Live 2"}}`), 202)
	errorCode(t, f.api("POST", "/me/personal/commands", access(duet), `{"kind":"space","session_id":"`+sessionA+`","args":{"op":"delete","space":"s1"}}`), 400, "invalid_request")
	// Offline computers take no commands.
	f.clock.Add(personalOnline + 1)
	errorCode(t, f.api("POST", "/me/personal/commands", access(duet), `{"kind":"stop","session_id":"`+sessionA+`"}`), 409, "device_offline")
	after := parse[listing](t, f.api("GET", "/me/personal", mm, ""))
	if after.Devices[0].Online || after.Sessions[0].State != "unknown" {
		t.Fatalf("%+v", after)
	}
	// Forgetting the computer drops its sessions.
	status(t, f.api("DELETE", "/me/personal/devices/mac-device-01", mm, ""), 204)
	if gone := parse[listing](t, f.api("GET", "/me/personal", mm, "")); len(gone.Sessions) != 0 {
		t.Fatalf("%+v", gone)
	}

	// The Duet link: only the account's app sees and ends it, never the broker
	// itself and never another account.
	type duetState struct{ Connected bool }
	if !parse[duetState](t, f.api("GET", "/me/personal/duet", mm, "")).Connected {
		t.Fatal("duet not connected")
	}
	if parse[duetState](t, f.api("GET", "/me/personal/duet", partner, "")).Connected {
		t.Fatal("partner sees the owner's duet")
	}
	status(t, f.api("GET", "/me/personal/duet", access(duet), ""), 401)
	status(t, f.api("DELETE", "/me/personal/duet", access(duet), ""), 401)
	status(t, f.api("DELETE", "/me/personal/duet", partner, ""), 204)
	status(t, f.api("GET", "/me/personal", access(duet), ""), 200)
	status(t, f.api("DELETE", "/me/personal/duet", mm, ""), 204)
	status(t, f.api("GET", "/me/personal", access(duet), ""), 401)
	if parse[duetState](t, f.api("GET", "/me/personal/duet", mm, "")).Connected {
		t.Fatal("duet still connected after disconnect")
	}
	status(t, f.api("GET", "/me/personal", mm, ""), 200)
}

func TestPersonalValidationAndBrokerOff(t *testing.T) {
	f := newFixture(t, nil)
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
	// Without CONTROL_BROKER_REDIRECTS the broker client does not exist.
	status(t, f.request(owner, "GET", "/authorize?"+authQuery(brokerClient, brokerCallback).Encode(), "", "", ""), 400)
	v := url.Values{"grant_type": {"refresh_token"}, "client_id": {brokerClient}, "refresh_token": {strings.Repeat("A", 43)}}
	errorCode(t, f.token(v), 400, "invalid_grant")
}

// A site restart (every deploy runs schema.sql) keeps the Duet's account
// link: the broker's refresh token still renews afterwards.
func TestBrokerLinkSurvivesSiteRestart(t *testing.T) {
	withBroker(t)
	f := newFixture(t, nil)
	owner := f.signIn(t, "gabriel@example.com")
	duet := f.authenticate(t, owner, brokerClient, brokerCallback)
	var seq int
	var name, path string
	scan(f.s.db.QueryRow(`PRAGMA database_list`), &seq, &name, &path)
	old := f.s
	old.close()
	s, err := openSite(path, site{issuer: old.issuer, key: old.key, syncKey: old.syncKey, mail: old.mail, founders: old.founders, hub: old.hub, now: old.now})
	if err != nil {
		t.Fatal(err)
	}
	f.s, f.handler = s, s.handler()
	var revoked int
	scan(s.db.QueryRow(`SELECT count(*) FROM families WHERE client=? AND revoked=1`, brokerClient), &revoked)
	if revoked != 0 {
		t.Fatalf("the restart revoked %d broker families", revoked)
	}
	next := parse[map[string]any](t, f.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {brokerClient}, "refresh_token": {duet["refresh_token"].(string)}}))
	if next["refresh_token"] == nil {
		t.Fatalf("broker refresh after restart: %+v", next)
	}
}
