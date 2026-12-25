//go:build darwin

package vault

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Keychain stores generic passwords in the user's login keychain through
// /usr/bin/security. Values are hex-encoded and the add command is passed on
// stdin (security -i), so no secret appears in a process argument list.
type Keychain struct{ ns string }

func native(ns string) Vault { return &Keychain{ns: ns} }

// Name implements Vault.
func (k *Keychain) Name() string { return "macos-keychain" }

const securityTool = "/usr/bin/security"

func (k *Keychain) account(key string) string { return k.ns + "/" + key }

// absent reports that the keychain was searched and has no such item. While the
// person's login session is broken security(1) exits with the same 44, after a
// line that says the search itself failed: that is no answer, and taking it for
// one would sign the person out.
func absent(err error, stderr string) bool {
	var exit interface{ ExitCode() int }
	return errors.As(err, &exit) && exit.ExitCode() == 44 && strings.Count(strings.TrimSpace(stderr), "\n") == 0
}

// Get implements Vault.
func (k *Keychain) Get(key string) (string, error) {
	if !validKey(key) {
		return "", errKey
	}
	var out, errb bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), keychainTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, securityTool, "find-generic-password", "-s", service, "-a", k.account(key), "-w")
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if absent(err, errb.String()) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("keychain read: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	raw, err := hex.DecodeString(strings.TrimSpace(out.String()))
	if err != nil {
		return "", errors.New("keychain item is not an mm value")
	}
	return string(raw), nil
}

// Set implements Vault.
func (k *Keychain) Set(key, value string) error {
	if !validKey(key) {
		return errKey
	}
	encoded := hex.EncodeToString([]byte(value))
	var errb bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), keychainTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, securityTool, "-i")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -s %s -a %s -l %s -w %s\n", service, k.account(key), service, encoded))
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("keychain write: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	// security -i reports failures only on stderr; confirm by reading back.
	got, err := k.Get(key)
	if err != nil || got != value {
		return fmt.Errorf("keychain write not confirmed: %s", strings.TrimSpace(errb.String()))
	}
	return nil
}

// Delete implements Vault.
func (k *Keychain) Delete(key string) error {
	if !validKey(key) {
		return errKey
	}
	var errb bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), keychainTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, securityTool, "delete-generic-password", "-s", service, "-a", k.account(key))
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		if absent(err, errb.String()) {
			return nil
		}
		return fmt.Errorf("keychain delete: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	return nil
}

// keychainTimeout bounds each security(1) call so a stalled Keychain never
// holds mm's login or sync forever.
const keychainTimeout = 30 * time.Second
