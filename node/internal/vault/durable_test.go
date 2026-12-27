package vault

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"megamind/node/internal/paths"
)

// moody is an OS store that can stop taking writes or answering at all.
type moody struct {
	*File
	readonly, locked bool
}

var errMoody = errors.New("signal: killed")

func (m *moody) Get(key string) (string, error) {
	if m.locked {
		return "", errMoody
	}
	return m.File.Get(key)
}

func (m *moody) Set(key, value string) error {
	if m.locked || m.readonly {
		return errMoody
	}
	return m.File.Set(key, value)
}

func (m *moody) Delete(key string) error {
	if m.locked {
		return errMoody
	}
	return m.File.Delete(key)
}

func durableCase(t *testing.T) (*moody, string, func() Vault) {
	t.Helper()
	dir := t.TempDir()
	store, path := &moody{File: NewFile(filepath.Join(dir, "store.json"))}, filepath.Join(dir, "pending.json")
	// Each call is a new process.
	return store, path, func() Vault { return NewCached(NewDurable(store, path)) }
}

func want(t *testing.T, v Vault, key, value string) {
	t.Helper()
	if got, err := v.Get(key); err != nil || got != value {
		t.Fatalf("Get(%s) = %q, %v; want %q", key, got, err, value)
	}
}

func TestDurableBehavior(t *testing.T) {
	_, _, open := durableCase(t)
	exercise(t, open())
}

// The token is spent at the server, the store fails, mm restarts.
func TestDurableKeepsAFailedWrite(t *testing.T) {
	store, path, open := durableCase(t)
	v := open()
	must(t, v.Set("refresh:a", "one"))
	must(t, v.Delete("refresh:a"))
	store.readonly = true
	must(t, v.Set("refresh:a", "successor"))
	want(t, v, "refresh:a", "successor")
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "successor") {
		t.Fatalf("the file: %v, plain text: %v", err, err == nil)
	}

	want(t, open(), "refresh:a", "successor") // still not writable

	store.locked = true
	if _, err := open().Get("refresh:a"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("a locked store looks like a missing token: %v", err)
	}

	store.locked, store.readonly = false, false
	want(t, open(), "refresh:a", "successor")
	want(t, store, "refresh:a", "successor")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the file stays after the store took the value: %v", err)
	}
}

// A kept value never comes back after a newer one or after a delete.
func TestDurableKeptValueIsReplaced(t *testing.T) {
	store, path, open := durableCase(t)
	v := open()
	fail := func(value string) {
		t.Helper()
		store.readonly = true
		must(t, v.Set("k", value))
		store.readonly = false
	}
	must(t, v.Set("other", "x"))
	fail("old")
	must(t, v.Set("k", "new"))
	want(t, open(), "k", "new")
	fail("gone")
	must(t, v.Delete("k"))
	if _, err := open().Get("k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a deleted value came back: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an empty file stays")
	}
}

// Without a key there is no file: the caller hears of it, and the value lasts
// as long as the process.
func TestDurableWithoutAKey(t *testing.T) {
	store, path, open := durableCase(t)
	store.readonly = true
	v := open()
	if err := v.Set("k", "value"); !errors.Is(err, errMoody) {
		t.Fatalf("Set = %v", err)
	}
	want(t, v, "k", "value")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a value was written without a key")
	}
}

// Somebody emptied the store: what the file has cannot be opened, and is dropped.
func TestDurableStoreWasReset(t *testing.T) {
	store, path, open := durableCase(t)
	v := open()
	_ = v.Set("other", "x")
	store.readonly = true
	_ = v.Set("k", "value")
	store.readonly = false
	must(t, store.Delete(sealKey))
	if _, err := open().Get("k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get = %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the file stays")
	}
}

// The store of the system may refuse a write: Open never gives it bare.
func TestOpenKeepsWhatTheStoreRefuses(t *testing.T) {
	t.Setenv("MEGAMIND_VAULT", "")
	v, err := Open(paths.New(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	switch inner := v.(*Cached).inner.(type) {
	case *Durable, *File:
	default:
		t.Fatalf("%T can lose a sign-in", inner)
	}
}
