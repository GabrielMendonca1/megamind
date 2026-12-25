package vault

import (
	"errors"
	"testing"
)

type exited int

func (exited) Error() string   { return "exit" }
func (e exited) ExitCode() int { return int(e) }

// What security(1) wrote on a Mac whose login session was broken (2026-12-25),
// and on a healthy one.
func TestKeychainAbsent(t *testing.T) {
	const missing = "security: SecKeychainSearchCopyNext: The specified item could not be found in the keychain.\n"
	const broken = "security: SecKeychainSearchCreateFromAttributes: One or more parameters passed to a function were not valid.\n" + missing
	for _, c := range []struct {
		err    error
		stderr string
		want   bool
	}{
		{exited(44), missing, true},
		{exited(44), broken, false},
		{exited(36), "security: SecKeychainItemCopyContent: User interaction is not allowed.\n", false},
		{errors.New("signal: killed"), "", false},
	} {
		if got := absent(c.err, c.stderr); got != c.want {
			t.Errorf("absent(%v, %q) = %v", c.err, c.stderr, got)
		}
	}
}
