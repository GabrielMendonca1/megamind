package engine

import (
	"context"
	"sync"
	"testing"

	"megamind/node/internal/vault"
)

// The 0.4.0 sign-out: at daemon start the sync, the personal report and the
// personal command poll asked for a site token at once, the same refresh
// token went to the site twice and the site revoked the family. Refreshes
// are serialized: every caller gets a token, none is presented twice.
func TestConcurrentStartRefreshesOnce(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	h.e.mu.Lock()
	clear(h.e.access) // a fresh daemon: nothing cached
	h.e.mu.Unlock()
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for range 3 { // personal report, personal commands, integrations
		wg.Go(func() {
			for range 4 {
				if _, err := h.e.accessToken(ctx, accA, site.URL); err != nil {
					errs <- err
				}
			}
		})
	}
	wg.Go(func() {
		if err := h.e.Sync(ctx); err != nil {
			errs <- err
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	site.Lock(func() {
		if site.Reused != 0 {
			t.Fatalf("a spent refresh token was presented %d times", site.Reused)
		}
	})
	if !h.e.Status().SignedIn {
		t.Fatal("signed out")
	}
}

// staleOnce hands out a spent refresh token once, as if another process of
// the root read the vault, rotated the token and stored the newer one while
// this one was already on its way to the site.
type staleOnce struct {
	vault.Vault
	mu         sync.Mutex
	key, stale string
	skipDelete bool
}

func (v *staleOnce) Get(key string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stale != "" && key == v.key {
		s := v.stale
		v.stale, v.skipDelete = "", true
		return s, nil
	}
	return v.Vault.Get(key)
}

// Delete of the stale read: the other process stores its newer token after it.
func (v *staleOnce) Delete(key string) error {
	v.mu.Lock()
	skip := v.skipDelete && key == v.key
	v.skipDelete = false
	v.mu.Unlock()
	if skip {
		return nil
	}
	return v.Vault.Delete(key)
}

// A refusal of a token the vault no longer holds is not a sign-out: mm
// retries with the newer token another process stored.
func TestRefreshRejectedButRotatedElsewhereKeepsSession(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	spent, _ := h.vault.Get(refreshKey(accA, site.URL))
	h.e.mu.Lock()
	clear(h.e.access)
	h.e.mu.Unlock()
	// "Another process" rotates: spent -> newer, stored in the vault.
	if _, err := h.e.accessToken(context.Background(), accA, site.URL); err != nil {
		t.Fatal(err)
	}
	h.e.mu.Lock()
	clear(h.e.access)
	h.e.mu.Unlock()
	h.e.opt.Vault = &staleOnce{Vault: h.vault, key: refreshKey(accA, site.URL), stale: spent}
	if _, err := h.e.accessToken(context.Background(), accA, site.URL); err != nil {
		t.Fatalf("signed out by a token rotated elsewhere: %v", err)
	}
	if err := h.e.Sync(context.Background()); err != nil || !h.e.Status().SignedIn {
		t.Fatalf("sync %v, signed in %v", err, h.e.Status().SignedIn)
	}
}

// A refusal of the token the vault holds still ends the site session.
func TestRefreshRejectedSignsOut(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	h.e.mu.Lock()
	clear(h.e.access)
	h.e.mu.Unlock()
	if err := h.vault.Set(refreshKey(accA, site.URL), "revoked-elsewhere"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.accessToken(context.Background(), accA, site.URL); err == nil {
		t.Fatal("a refused refresh token kept the session")
	}
}
