package account

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
)

// What only a person with a shell on the server can do, besides creating a
// company and a sign-in link.

// Admin serves the database admin page of one company until ctx ends.
func (s *Server) Admin(ctx context.Context, slug, listen string, ready func(url, email, password string)) error {
	settings, err := s.settings(slug)
	if err != nil {
		return err
	}
	return megamind.Admin(ctx, s.companyDir(slug), settings, listen, ready)
}

// Smoke is one step of a check in production.
func (s *Server) Smoke(slug, action, owner string) (string, error) {
	settings, err := s.settings(slug)
	if err != nil {
		return "", err
	}
	return megamind.Smoke(s.companyDir(slug), settings, action, owner)
}

func (s *Server) settings(slug string) (megamind.Settings, error) {
	var name string
	if !slugOK(slug) || !scan(s.readDB.QueryRow(`SELECT name FROM companies WHERE slug=?`, slug), &name) {
		return megamind.Settings{}, fmt.Errorf("no company %q", slug)
	}
	return megamind.Settings{Slug: slug, Name: name, URL: s.URL, Address: s.companyAddress(slug)}, nil
}

// retiredKeyAge is how long other programs may still check an ID token signed
// with the key before the last rotation.
const retiredKeyAge = 7 * 24 * time.Hour

func retiredKeyPath(data string) string { return filepath.Join(data, "server.key.previous") }

// RotateKey makes a new server.key, used from the next start. People stay
// signed in, computers stay registered and invitation links already sent keep
// working: those are stored as hashes. A sign-in code not used yet must be
// asked for again, and an invitation e-mail not sent yet must be reissued.
func RotateKey(data string) error {
	path := filepath.Join(data, "server.key")
	old, err := serverKey(path)
	if err != nil {
		return err
	}
	if err := writeKey(retiredKeyPath(data), old); err != nil {
		return err
	}
	return writeKey(path, randBytes(32))
}

func writeKey(path string, key []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".key-") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(hex.EncodeToString(key) + "\n")
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// retiredKey is the key before the last rotation, while it is still published.
func (s *Server) retiredKey() []byte {
	info, err := os.Stat(retiredKeyPath(s.Data))
	if err != nil || s.now().Sub(info.ModTime()) > retiredKeyAge {
		return nil
	}
	key, err := serverKey(retiredKeyPath(s.Data))
	if err != nil {
		return nil
	}
	return key
}
