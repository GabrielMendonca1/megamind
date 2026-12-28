package presence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

//go:embed helper
var helper embed.FS // presence.bin is there when presence.sh ran before the build

// run starts the helper from dir, where it writes it first.
func run(ctx context.Context, dir string, in []byte, args ...string) ([]string, error) {
	bin, err := helper.ReadFile("helper/presence.bin")
	if err != nil {
		return nil, ErrUnavailable
	}
	path := filepath.Join(dir, fmt.Sprintf("presence-%x", sha256.Sum256(bin))[:25])
	if old, err := os.ReadFile(path); err != nil || !bytes.Equal(old, bin) {
		tmp, err := os.CreateTemp(dir, ".presence-*")
		if err != nil {
			return nil, err
		}
		defer os.Remove(tmp.Name())
		_, err = tmp.Write(bin)
		if err = errors.Join(err, tmp.Chmod(0o700), tmp.Close()); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp.Name(), path); err != nil {
			return nil, err
		}
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdin = bytes.NewReader(in)
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		switch exit.ExitCode() {
		case 2:
			return nil, ErrRefused
		case 3:
			return nil, ErrUnavailable
		}
		return nil, fmt.Errorf("the fingerprint helper failed: %s", strings.TrimSpace(string(exit.Stderr)))
	}
	return strings.Fields(string(out)), err
}

// Create makes a new key. Nobody is asked yet.
func Create(ctx context.Context, dir string) (Key, error) {
	out, err := run(ctx, dir, nil, "key")
	if err == nil && len(out) != 2 {
		err = errors.New("the fingerprint helper gave no key")
	}
	if err != nil {
		return Key{}, err
	}
	return Key{Blob: out[0], Public: out[1]}, nil
}

// Sign asks the person, showing reason, and signs message (ECDSA, SHA-256, DER).
func Sign(ctx context.Context, dir string, key Key, reason string, message []byte) (string, error) {
	out, err := run(ctx, dir, message, "sign", key.Blob, reason)
	if err == nil && len(out) != 1 {
		err = errors.New("the fingerprint helper gave no signature")
	}
	if err != nil {
		return "", err
	}
	return out[0], nil
}
