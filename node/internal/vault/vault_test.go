package vault

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func exercise(t *testing.T, v Vault) {
	t.Helper()
	if _, err := v.Get("refresh.acc_x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing key: %v", err)
	}
	for _, value := range []string{"first", "second value with spaces \"quotes\" and ünicode"} {
		must(t, v.Set("refresh.acc_x", value))
		got, err := v.Get("refresh.acc_x")
		if err != nil || got != value {
			t.Fatalf("got %q, %v", got, err)
		}
	}
	must(t, v.Delete("refresh.acc_x"))
	if err := v.Delete("refresh.acc_x"); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	if _, err := v.Get("refresh.acc_x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted key: %v", err)
	}
	if err := v.Set("bad key", "x"); err == nil {
		t.Fatal("key with a space was accepted")
	}
}

func TestFileVault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.json")
	exercise(t, NewFile(path))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("vault file mode: %v %v", info.Mode(), err)
		}
	}
}

// The native store is shared with the user's real keychain, so this runs only
// on request, under a namespace no real root can produce.
func TestNativeVault(t *testing.T) {
	if os.Getenv("MM_TEST_NATIVE_VAULT") != "1" {
		t.Skip("set MM_TEST_NATIVE_VAULT=1 to touch the OS credential store")
	}
	v := native("mm-test-" + namespace(t.TempDir()))
	if v == nil {
		t.Skip("no native vault on this machine")
	}
	exercise(t, v)
}

func TestNamespaceSeparatesRoots(t *testing.T) {
	if namespace("/a/.config/megamind") == namespace("/b/.config/megamind") {
		t.Fatal("two roots share a vault namespace")
	}
}

// must ends the test on an error.
func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
