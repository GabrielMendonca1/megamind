package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
)

func TestRegistrationObservationIsScopedAndTemporary(t *testing.T) {
	// An invitation accepted in a second browser needs no link lookup. The
	// directory acknowledges the account before it observes a device exchange.
	const email = "one@example.test"
	h := &fakeHub{slug: "equipe", requests: make(chan seenSync, 64)}
	var mu sync.Mutex
	var observed string
	var revision int64 = 1
	show := true
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path == hubPrefix+"/directory/members" {
			mu.Lock()
			defer mu.Unlock()
			items := []map[string]any{{"account": observed, "rev": revision, "state": "active"}}
			if show {
				items[0]["has_exchange_device"] = true
			}
			respond(w, 200, items)
			return
		}
		h.serve(w, r)
	}))
	defer server.Close()
	f := newFixture(t, publicHubClient(server))
	b := f.signIn(t, founderEmail)
	owner := access(f.authenticate(t, b, appClient, loopback))
	registerFake(t, f, h, owner)
	user := f.signIn(t, email)
	token := access(f.authenticate(t, user, appClient, loopback))
	mu.Lock()
	observed = f.profile(t, token).ID
	mu.Unlock()
	f.start(t)
	h.next(t, func(m seenSync) bool { return m.member.Email == founderEmail && m.member.Rev == 1 })
	join := func(email string, b *browserTest) {
		inv := f.createInvite(t, owner, h.slug, email, "creator")
		pageContains(t, f.page(b, "/app", nil), "/app/invites/"+inv.ID)
		status(t, f.page(b, "/app/invites/"+inv.ID, url.Values{}), 303)
		h.next(t, func(m seenSync) bool { return m.member.Email == email })
	}
	join(email, user)
	other := f.signIn(t, "other@example.test")
	join("other@example.test", other)
	eventually(t, func() bool { return companyState(t, f, token, h.slug).SyncState == syncReady })
	view := func(b *browserTest) *httptest.ResponseRecorder { return f.page(b, "/companies/"+h.slug, nil) }
	const msg = "dispositivo registrado na última verificação"
	reconcile := func() { f.s.reconcile(context.Background(), destination{h.slug, hubOrigin, hubPrefix, 1}) }
	pageLacks(t, view(b), msg)
	reconcile()
	pageContains(t, view(b), msg, "não indica presença")
	pageContains(t, view(user), msg)
	pageLacks(t, view(other), msg)
	mu.Lock()
	revision = 2
	mu.Unlock()
	reconcile()
	pageLacks(t, view(b), msg)
	mu.Lock()
	revision = 1
	mu.Unlock()
	reconcile()
	pageContains(t, view(b), msg)
	mu.Lock()
	show = false
	mu.Unlock()
	reconcile()
	pageLacks(t, view(b), msg)
	mu.Lock()
	show = true
	mu.Unlock()
	reconcile()
	pageContains(t, view(b), msg)
	f.clock.Add(901)
	pageLacks(t, view(b), msg)
}
