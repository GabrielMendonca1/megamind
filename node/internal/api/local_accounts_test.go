package api

import (
	"context"
	"os"
	"testing"
	"time"
)

// After an account switch mm still remembers where the previous account's
// sessions worked. A session of the new account that messages one of them is
// refused (403 not_your_session): mm neither opens a session in that folder
// nor picks an heir there. An ended session of its own account still reaches
// its heir.
func TestLocalMessagesToEndedSessionOfAnotherAccount(t *testing.T) {
	const other = "acc_bbbbbbbbbbbbbbbbbbbb"
	const (
		previous = "01000000-0000-4000-8000-0000000000a1" // acc's, ended
		ended    = "01000000-0000-4000-8000-0000000000b1" // other's, ended
		heirB    = "01000000-0000-4000-8000-0000000000b2" // other's, live
	)
	c, _, hub, _ := start(t)
	hub.Lock(func() { hub.Members[other] = []string{"lumen"} })
	shared := t.TempDir()
	signInMappedSession(t, c, shared)
	openSession(t, c, previous, shared, "pi", os.Getpid())
	sessionCall(t, c, "DELETE", "/v1/sessions/"+previous, nil, nil)

	var login struct {
		URL string `json:"authorize_url"`
	}
	sessionCall(t, c, "POST", "/v1/account/login", map[string]bool{"open_browser": false}, &login)
	if err := hub.Authorize(other, login.URL); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second) // slow Windows runners (CI 47660710065)
	for {
		var st struct {
			Account struct{ ID string }
			Login   struct{ State string }
		}
		sessionCall(t, c, "GET", "/v1/status", nil, &st)
		if st.Account.ID == other && st.Login.State == "done" {
			break
		}
		if time.Now().After(deadline) || st.Login.State == "failed" {
			t.Fatalf("second login: %+v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The switch closed acc's sessions; the new account opens its own, one
	// of them in the same folder.
	sender, elsewhere := sessionB, t.TempDir()
	openSession(t, c, sender, t.TempDir(), "pi", os.Getpid())
	openSession(t, c, ended, elsewhere, "pi", os.Getpid())
	openSession(t, c, heirB, elsewhere, "pi", os.Getpid())
	openSession(t, c, sessionA, shared, "pi", os.Getpid())
	sessionCall(t, c, "DELETE", "/v1/sessions/"+ended, nil, nil)

	for _, tc := range []struct {
		name string
		to   string
		body map[string]any
		heir string // "" when refused
	}{
		{"message to the previous account's ended session", previous, nil, ""},
		{"steer of the previous account's ended session", previous, map[string]any{"mode": "interrupt"}, ""},
		{"message to an ended session of the same account", ended, nil, heirB},
		{"steer of an ended session of the same account", ended, map[string]any{"mode": "queue"}, heirB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := map[string]any{"from_session_id": sender, "to_session_id": tc.to, "body": "hello"}
			if tc.body != nil {
				msg["steer"] = tc.body
			}
			var sent struct {
				To    string `json:"to_session_id"`
				State string
			}
			err := c.Do(context.Background(), "POST", "/v1/local/messages", msg, &sent)
			if tc.heir == "" {
				sessionError(t, err, 403, "not_your_session")
			} else if err != nil || sent.To != tc.heir {
				t.Fatalf("%+v %v", sent, err)
			}
		})
	}
	// Nothing reached the session of the new account in the previous
	// account's folder, and nothing was opened for the refused sends.
	var page struct{ Items []map[string]any }
	sessionCall(t, c, "GET", "/v1/sessions/"+sessionA+"/inbox", nil, &page)
	if len(page.Items) != 0 {
		t.Fatalf("refused message reached %s: %v", sessionA, page.Items)
	}
	var list struct {
		Items []struct {
			ID           string `json:"session_id"`
			OtherAccount bool   `json:"other_account"`
		}
	}
	sessionCall(t, c, "GET", "/v1/local/sessions?from_session_id="+sender, nil, &list)
	if len(list.Items) != 3 {
		t.Fatalf("sessions after refused sends: %+v", list.Items)
	}
	for _, it := range list.Items {
		if it.OtherAccount {
			t.Fatalf("same account marked: %+v", it)
		}
	}
	sessionError(t, c.Do(context.Background(), "GET", "/v1/local/sessions?from_session_id="+previous, nil, nil), 404, "not_found")
}
