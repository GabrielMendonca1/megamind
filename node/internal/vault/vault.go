// Package vault stores mm's secrets (site refresh tokens and device bearers)
// in the OS credential store: macOS Keychain, Windows Credential Manager, the
// Linux Secret Service, or a 0600 file where none of those is available.
package vault

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"megamind/node/internal/fsx"
	"megamind/node/internal/paths"
)

// ErrNotFound is returned by Get for an absent key.
var ErrNotFound = errors.New("secret not found")

// Vault is a flat secret map. Keys are ASCII identifiers chosen by mm.
type Vault interface {
	Get(key string) (string, error)
	Set(key, value string) error
	Delete(key string) error
	// Name identifies the backend for status output.
	Name() string
}

const service = "megamind-mm"

// namespace keeps personas (distinct MEGAMIND_HOME roots) apart in a
// machine-wide store.
func namespace(root string) string {
	sum := sha256.Sum256([]byte(root))
	return hex.EncodeToString(sum[:8])
}

// Open picks the backend. MEGAMIND_VAULT=file forces the file vault.
func Open(layout paths.Layout) (Vault, error) {
	switch os.Getenv("MEGAMIND_VAULT") {
	case "file":
		return NewCached(NewFile(layout.VaultFile())), nil
	case "", "native":
	default:
		return nil, errors.New("MEGAMIND_VAULT must be file or native")
	}
	if v := native(namespace(layout.Root)); v != nil {
		return NewCached(NewDurable(v, filepath.Join(layout.State, "vault-pending.json"))), nil
	}
	return NewCached(NewFile(layout.VaultFile())), nil
}

type entryState uint8

const (
	entryUnknown entryState = iota // a write failed: the backing state is unknown
	entryFound
	entryAbsent
)

type cacheEntry struct {
	value   string
	state   entryState
	seq     uint64        // changes on every write and fill of the key
	expires time.Duration // entryAbsent only, as Cached.since
}

// absentTTL bounds how long Get trusts a cached absence, so a key that
// appears in the backing store (keychain unlocked, written by another tool)
// is read within that time.
const absentTTL = 5 * time.Second

// sweepEvery is how many absent or unknown entries are recorded between
// sweeps that drop expired absences and unknown entries, so deleted keys and
// failed writes (pending revocations use a fresh key each) are not retained.
const sweepEvery = 64

// Cached wraps any Vault with an in-memory read-through cache, eliminating
// per-request OS keychain subprocess forks. Present values have no expiry:
// the process that holds the root lock (the daemon, or an in-process CLI when
// no daemon runs) is the only writer of its vault namespace, and all its
// writes go through Set and Delete here, so a cached value can only go stale
// when something outside mm edits the store. The cache holds the present
// keys, absences recorded within absentTTL and at most sweepEvery more
// absent or unknown entries.
type Cached struct {
	inner      Vault
	now        func() time.Time
	base       time.Time
	mu         sync.RWMutex
	seq        uint64
	sweeps     uint64 // a fill that spans a sweep is not cached
	transients int    // absent and unknown entries recorded since the last sweep
	items      map[string]cacheEntry
}

// NewCached returns a thread-safe cached wrapper around inner. If inner is
// already a *Cached, it is returned directly.
func NewCached(inner Vault) *Cached {
	if c, ok := inner.(*Cached); ok {
		return c
	}
	return &Cached{inner: inner, now: time.Now, base: time.Now(), items: make(map[string]cacheEntry)}
}

// since is the monotonic time since the cache was created.
func (c *Cached) since() time.Duration { return c.now().Sub(c.base) }

// Name implements Vault.
func (c *Cached) Name() string { return c.inner.Name() }

// Get implements Vault. A read from the backing store is cached only if no
// Set, Delete or other fill of the key, and no sweep, completed while it ran.
func (c *Cached) Get(key string) (string, error) {
	if !validKey(key) {
		return "", errKey
	}
	c.mu.RLock()
	e, ok := c.items[key]
	sweeps := c.sweeps
	c.mu.RUnlock()
	if ok {
		switch {
		case e.state == entryFound:
			return e.value, nil
		case e.state == entryAbsent && c.since() < e.expires:
			return "", ErrNotFound
		}
	}
	v, err := c.inner.Get(key)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", err
	}
	c.mu.Lock()
	if cur := c.items[key]; cur.seq == e.seq && c.sweeps == sweeps {
		c.seq++
		if err != nil {
			c.recordTransientLocked(key, entryAbsent)
		} else {
			c.items[key] = cacheEntry{value: v, state: entryFound, seq: c.seq}
		}
	}
	c.mu.Unlock()
	if err != nil {
		return "", err
	}
	return v, nil
}

// Set implements Vault.
func (c *Cached) Set(key, value string) error {
	if !validKey(key) {
		return errKey
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	if err := c.inner.Set(key, value); err != nil {
		c.recordTransientLocked(key, entryUnknown)
		return err
	}
	c.items[key] = cacheEntry{value: value, state: entryFound, seq: c.seq}
	return nil
}

// Delete implements Vault.
func (c *Cached) Delete(key string) error {
	if !validKey(key) {
		return errKey
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	if err := c.inner.Delete(key); err != nil {
		c.recordTransientLocked(key, entryUnknown)
		return err
	}
	c.recordTransientLocked(key, entryAbsent)
	return nil
}

// recordTransientLocked records an absence or an unknown state of key at
// the current seq and sweeps every sweepEvery such records. mu must be held
// for writing.
func (c *Cached) recordTransientLocked(key string, state entryState) {
	now := c.since()
	c.items[key] = cacheEntry{state: state, seq: c.seq, expires: now + absentTTL}
	if c.transients++; c.transients < sweepEvery {
		return
	}
	c.transients = 0
	c.sweeps++
	for k, e := range c.items {
		if e.state == entryUnknown || (e.state == entryAbsent && now >= e.expires) {
			delete(c.items, k)
		}
	}
}

// File is a JSON map in one 0600 file. It is the Linux fallback and the test
// fake; it is never chosen on macOS or Windows unless MEGAMIND_VAULT=file.
type File struct {
	path string
	mu   sync.Mutex
}

// NewFile returns a file vault at path.
func NewFile(path string) *File { return &File{path: path} }

// Name implements Vault.
func (f *File) Name() string { return "file" }

func (f *File) load() (map[string]string, error) {
	data, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// Get implements Vault.
func (f *File) Get(key string) (string, error) {
	if !validKey(key) {
		return "", errKey
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	m, err := f.load()
	if err != nil {
		return "", err
	}
	v, ok := m[key]
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}

func (f *File) update(key string, change func(map[string]string)) error {
	if !validKey(key) {
		return errKey
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	m, err := f.load()
	if err != nil {
		return err
	}
	change(m)
	if err := fsx.ProtectDir(filepath.Dir(f.path)); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return fsx.WriteFile(f.path, data)
}

// Set implements Vault.
func (f *File) Set(key, value string) error {
	return f.update(key, func(m map[string]string) { m[key] = value })
}

// Delete implements Vault.
func (f *File) Delete(key string) error {
	return f.update(key, func(m map[string]string) { delete(m, key) })
}

// Keys lists stored keys (tests).
func (f *File) Keys() []string {
	m, _ := f.load()
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// validKey limits keys to characters every backend accepts unquoted.
func validKey(key string) bool {
	return key != "" && len(key) <= 200 && strings.Trim(key, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.:-") == ""
}

var errKey = errors.New("invalid vault key")
