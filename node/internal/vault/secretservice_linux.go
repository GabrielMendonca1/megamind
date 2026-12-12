//go:build linux

package vault

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// SecretService uses libsecret's secret-tool. It is chosen only when the tool
// exists and a session bus is reachable; otherwise Open falls back to the
// 0600 file vault.
type SecretService struct {
	ns   string
	tool string
}

func native(ns string) Vault {
	tool, err := exec.LookPath("secret-tool")
	if err != nil || os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		return nil
	}
	s := &SecretService{ns: ns, tool: tool}
	// A probe lookup fails fast when no keyring daemon answers.
	if _, err := s.Get("probe"); err != nil && !errors.Is(err, ErrNotFound) {
		return nil
	}
	return s
}

// Name implements Vault.
func (s *SecretService) Name() string { return "secret-service" }

func (s *SecretService) attrs(key string) []string {
	return []string{"service", service, "account", s.ns + "/" + key}
}

// Get implements Vault.
func (s *SecretService) Get(key string) (string, error) {
	if !validKey(key) {
		return "", errKey
	}
	var out, errb bytes.Buffer
	cmd := exec.Command(s.tool, append([]string{"lookup"}, s.attrs(key)...)...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if strings.TrimSpace(errb.String()) == "" {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("secret-tool lookup: %s", strings.TrimSpace(errb.String()))
	}
	raw, err := hex.DecodeString(strings.TrimSpace(out.String()))
	if err != nil {
		return "", errors.New("secret is not an mm value")
	}
	return string(raw), nil
}

// Set implements Vault.
func (s *SecretService) Set(key, value string) error {
	if !validKey(key) {
		return errKey
	}
	var errb bytes.Buffer
	cmd := exec.Command(s.tool, append([]string{"store", "--label=" + service}, s.attrs(key)...)...)
	cmd.Stdin = strings.NewReader(hex.EncodeToString([]byte(value)))
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("secret-tool store: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	return nil
}

// Delete implements Vault.
func (s *SecretService) Delete(key string) error {
	if !validKey(key) {
		return errKey
	}
	_ = exec.Command(s.tool, append([]string{"clear"}, s.attrs(key)...)...).Run()
	return nil
}
