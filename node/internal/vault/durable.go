package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"megamind/node/internal/fsx"
)

// Durable keeps a value the OS store refused to take. A refresh token is spent
// at the server before its successor is stored: when the store fails in
// between (the Mac goes to sleep, the person logs out), losing the successor
// signs the person out.
//
// Such a value goes to a file, sealed with a key that is itself in the OS
// store, so the file alone opens nothing. The next read moves it to the store.
type Durable struct {
	inner Vault
	path  string
	mu    sync.Mutex
	key   []byte
	// unsaved are values neither the store nor the file took. They last as
	// long as the process.
	unsaved map[string]string
}

const sealKey = "pending-seal"

// NewDurable returns inner with its failed writes kept in the file at path.
func NewDurable(inner Vault, path string) *Durable {
	return &Durable{inner: inner, path: path, unsaved: map[string]string{}}
}

// Name implements Vault.
func (d *Durable) Name() string { return d.inner.Name() }

// seal is the cipher of the file. Only a write makes the key.
func (d *Durable) seal(create bool) (cipher.AEAD, error) {
	if d.key == nil {
		v, err := d.inner.Get(sealKey)
		if create && errors.Is(err, ErrNotFound) {
			v = rand.Text() + rand.Text()
			err = d.inner.Set(sealKey, v)
		}
		if err != nil {
			return nil, err
		}
		if len(v) < 32 {
			return nil, errors.New("the vault's key is damaged")
		}
		d.key = []byte(v[:32])
	}
	block, err := aes.NewCipher(d.key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (d *Durable) load() (map[string][]byte, error) {
	m := map[string][]byte{}
	raw, err := os.ReadFile(d.path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(d.path), err)
	}
	return m, nil
}

func (d *Durable) save(m map[string][]byte) error {
	if len(m) == 0 {
		if err := os.Remove(d.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := fsx.ProtectDir(filepath.Dir(d.path)); err != nil {
		return err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return fsx.WriteFile(d.path, raw)
}

// drop forgets the kept value of key. A caller that cannot drop it must stop:
// it would come back in place of a newer one.
func (d *Durable) drop(key string) error {
	delete(d.unsaved, key)
	m, err := d.load()
	if err != nil {
		return err
	}
	if _, ok := m[key]; !ok {
		return nil
	}
	delete(m, key)
	return d.save(m)
}

func (d *Durable) keep(key, value string) error {
	aead, err := d.seal(false)
	if err != nil {
		return err
	}
	m, err := d.load()
	if err != nil {
		return err
	}
	m[key] = aead.Seal(nil, nil, []byte(value), []byte(key))
	return d.save(m)
}

// kept is the value of key the store did not take.
func (d *Durable) kept(key string) (string, bool, error) {
	if v, ok := d.unsaved[key]; ok {
		return v, true, nil
	}
	m, err := d.load()
	if err != nil {
		return "", false, err
	}
	sealed, ok := m[key]
	if !ok {
		return "", false, nil
	}
	aead, err := d.seal(false)
	if errors.Is(err, ErrNotFound) {
		return "", false, d.drop(key) // the store was reset: nothing opens it
	}
	if err != nil {
		return "", false, err // locked: not the same as absent
	}
	v, err := aead.Open(nil, nil, sealed, []byte(key))
	if err != nil {
		return "", false, d.drop(key)
	}
	return string(v), true, nil
}

// Get implements Vault.
func (d *Durable) Get(key string) (string, error) {
	if !validKey(key) {
		return "", errKey
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v, ok, err := d.kept(key)
	if err != nil {
		return "", err
	}
	if !ok {
		return d.inner.Get(key)
	}
	if d.inner.Set(key, v) == nil {
		_ = d.drop(key) // the store has the same value
	}
	return v, nil
}

// Set implements Vault. It fails only when the value would not survive the
// process; Get still answers it until then.
func (d *Durable) Set(key, value string) error {
	if !validKey(key) {
		return errKey
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, _ = d.seal(true) // while the store answers
	if err := d.drop(key); err != nil {
		d.unsaved[key] = value
		return err
	}
	err := d.inner.Set(key, value)
	if err == nil || d.keep(key, value) == nil {
		return nil
	}
	d.unsaved[key] = value
	return err
}

// Delete implements Vault.
func (d *Durable) Delete(key string) error {
	if !validKey(key) {
		return errKey
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, _ = d.seal(true) // a spent token is deleted first, then its successor stored
	if err := d.inner.Delete(key); err != nil {
		return err
	}
	return d.drop(key)
}
