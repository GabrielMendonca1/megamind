package engine

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	"megamind/node/internal/paths"
	"megamind/node/internal/vault"
)

// readonlyStore is an OS store that sometimes takes no writes, as the macOS
// Keychain while the Mac goes to sleep.
type readonlyStore struct {
	vault.Vault
	on atomic.Bool
}

func (s *readonlyStore) Set(key, value string) error {
	if s.on.Load() {
		return errors.New("keychain write: signal: killed")
	}
	return s.Vault.Set(key, value)
}

// The server spent the token, the store refused its successor, and mm started
// again: the person is still signed in, and no spent token was sent.
func TestRefreshSurvivesAStoreThatFails(t *testing.T) {
	site := newSite(t)
	site.AccessTTL = 25 // a refresh on every sync
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	layout := paths.New(h.root)
	store := &readonlyStore{Vault: h.vault}
	start := func() *Engine {
		t.Helper()
		v := vault.NewCached(vault.NewDurable(store, filepath.Join(layout.State, "vault-pending.json")))
		e, err := New(Options{Layout: layout, Vault: v, HTTP: site.Client(), Site: site.URL, Hostname: "test-host", Browser: h.e.opt.Browser, Logf: t.Logf})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	h.e = start()
	h.login()
	for _, readonly := range []bool{true, true, false, false} {
		store.on.Store(readonly)
		if err := h.e.Sync(context.Background()); err != nil {
			t.Fatalf("store read-only %v: %v", readonly, err)
		}
		h.e = start()
		if !h.e.Status().SignedIn {
			t.Fatalf("store read-only %v: signed out", readonly)
		}
	}
	site.Lock(func() {
		if site.Reused != 0 {
			t.Fatalf("a spent refresh token was sent %d times", site.Reused)
		}
	})
}

// mm 0.6.0 left a person signed out although the token was still good. The next
// start signs in with it; one the server refuses is asked once and stays out.
func TestStartSignsInWithAKeptToken(t *testing.T) {
	site := newSite(t)
	site.AccessTTL = 25
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	h.e.serverSignedOut(accA, site.URL, ErrSignedOut)
	if h.e.Status().SignedIn {
		t.Fatal("not signed out")
	}
	h.e.restoreSignIns()
	if err := h.e.Sync(context.Background()); err != nil || !h.e.Status().SignedIn {
		t.Fatalf("sync %v, signed in %v", err, h.e.Status().SignedIn)
	}

	if err := h.vault.Set(refreshKey(accA, site.URL), "revoked-elsewhere"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		h.e.serverSignedOut(accA, site.URL, ErrSignedOut)
		h.e.restoreSignIns()
		if err := h.e.Sync(context.Background()); !errors.Is(err, ErrSignedOut) || h.e.Status().SignedIn {
			t.Fatalf("a refused token: sync %v, signed in %v", err, h.e.Status().SignedIn)
		}
	}
}
