package vault

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// gatedVault is a map whose next Get can be held after it has read the value.
type gatedVault struct {
	mu      sync.Mutex
	data    map[string]string
	entered chan struct{}
	release chan struct{}
}

func (g *gatedVault) Name() string { return "gated" }

func (g *gatedVault) hold() (entered, release chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.entered, g.release = make(chan struct{}), make(chan struct{})
	return g.entered, g.release
}

func (g *gatedVault) Get(key string) (string, error) {
	g.mu.Lock()
	v, ok := g.data[key]
	entered, release := g.entered, g.release
	g.entered, g.release = nil, nil
	g.mu.Unlock()
	if entered != nil {
		close(entered)
		<-release
	}
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}

func (g *gatedVault) Set(key, value string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.data[key] = value
	return nil
}

func (g *gatedVault) Delete(key string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.data, key)
	return nil
}

// A fill that read the backing store before a Set or Delete completed must
// not replace the newer cache entry.
func TestCachedFillDoesNotOverwriteNewerWrite(t *testing.T) {
	const key = "device.acc_1.arca"
	for _, tc := range []struct {
		name    string
		initial map[string]string
		write   func(*Cached) error
		want    string // "" means absent
	}{
		{"set after stale read", map[string]string{key: "old"}, func(c *Cached) error { return c.Set(key, "new") }, "new"},
		{"delete after stale read", map[string]string{key: "old"}, func(c *Cached) error { return c.Delete(key) }, ""},
		{"set after absent read", map[string]string{}, func(c *Cached) error { return c.Set(key, "new") }, "new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := &gatedVault{data: tc.initial}
			c := NewCached(inner)
			entered, release := inner.hold()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = c.Get(key)
			}()
			<-entered
			if err := tc.write(c); err != nil {
				t.Fatal(err)
			}
			close(release)
			<-done
			got, err := c.Get(key)
			switch {
			case tc.want == "" && !errors.Is(err, ErrNotFound):
				t.Fatalf("got %q %v, want absent", got, err)
			case tc.want != "" && (err != nil || got != tc.want):
				t.Fatalf("got %q %v, want %q", got, err, tc.want)
			}
		})
	}
}

// An absence is cached only briefly; a key written behind the cache is then
// read from the backing store.
func TestCachedAbsenceExpires(t *testing.T) {
	const key = "device.acc_1.arca"
	inner := &gatedVault{data: map[string]string{}}
	c := NewCached(inner)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	if _, err := c.Get(key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want absent, got %v", err)
	}
	inner.data[key] = "late"
	if _, err := c.Get(key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("absence not cached: %v", err)
	}
	now = now.Add(absentTTL)
	if got, err := c.Get(key); err != nil || got != "late" {
		t.Fatalf("got %q %v after the absence expired", got, err)
	}
}

// Deleted keys are not retained beyond their absence lifetime and one sweep
// interval.
func TestCachedDropsExpiredAbsences(t *testing.T) {
	inner := &gatedVault{data: map[string]string{}}
	c := NewCached(inner)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	for i := range 1000 {
		key := fmt.Sprintf("pending.%04d", i)
		if err := c.Set(key, "bearer"); err != nil {
			t.Fatal(err)
		}
		if err := c.Delete(key); err != nil {
			t.Fatal(err)
		}
		now = now.Add(absentTTL / 10)
	}
	c.mu.RLock()
	n := len(c.items)
	c.mu.RUnlock()
	if n > 10+sweepEvery {
		t.Fatalf("%d entries retained for 1000 deleted keys", n)
	}
}

// A fill that started before a key was deleted is not cached after a sweep
// has dropped the deletion's entry.
func TestCachedFillAcrossSweep(t *testing.T) {
	const key = "device.acc_1.arca"
	inner := &gatedVault{data: map[string]string{key: "old"}}
	c := NewCached(inner)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	entered, release := inner.hold()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = c.Get(key)
	}()
	<-entered
	if err := c.Delete(key); err != nil {
		t.Fatal(err)
	}
	now = now.Add(absentTTL)
	for i := range sweepEvery {
		if err := c.Delete(fmt.Sprintf("pending.%04d", i)); err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	<-done
	if got, err := c.Get(key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %q %v, want absent", got, err)
	}
}

type failingVault struct{ gatedVault }

func (*failingVault) Set(string, string) error { return errors.New("keychain locked") }
func (*failingVault) Delete(string) error      { return errors.New("keychain locked") }

// Failed writes to distinct keys are not retained without bound.
func TestCachedDropsUnknownEntries(t *testing.T) {
	c := NewCached(&failingVault{gatedVault{data: map[string]string{}}})
	for i := range 1000 {
		key := fmt.Sprintf("pending.%04d", i)
		if c.Set(key, "bearer") == nil || c.Delete(key) == nil {
			t.Fatal("failed write reported success")
		}
	}
	c.mu.RLock()
	n := len(c.items)
	c.mu.RUnlock()
	if n > sweepEvery {
		t.Fatalf("%d entries retained for 1000 failed writes", n)
	}
}
