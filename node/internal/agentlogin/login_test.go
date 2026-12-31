package agentlogin

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

const claude = "anthropic"

func put(t *testing.T, dir, file, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}
func get(t *testing.T, dir, file string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
func TestThreeAccounts(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	const original = `{"anthropic":{"type":"oauth","access":"a","refresh":"r1"}}`
	put(t, dir, "auth.json", original)
	put(t, dir, "accounts.json", `{"version":1,"active":{},"accounts":{"other":{"user":{"key":"keep"}}},"extra":1}`)
	if err := Run([]string{"save", claude, "first"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"second", "third"} {
		var temp string
		err := login(dir, claude, name, false, func(path string) error {
			temp = path
			if temp == dir {
				t.Fatal("live login")
			}
			put(t, path, "auth.json", `{"anthropic":{"type":"oauth","access":"`+name+`","refresh":"r"}}`)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(temp); !os.IsNotExist(err) {
			t.Fatal("temporary profile left behind")
		}
	}
	b, err := readBucket(dir, claude, "unused")
	if err != nil {
		t.Fatal(err)
	}
	if len(b.accounts[claude]) != 3 || b.active[claude] != "first" || b.accounts["other"]["user"] == nil || string(b.raw["extra"]) != "1" || get(t, dir, "auth.json") != original {
		t.Fatal("lost an account or changed the active login")
	}
}
func TestCancelledOrInvalidLoginDoesNotWrite(t *testing.T) {
	dir := t.TempDir()
	for _, data := range []string{"", `{}`, `{"anthropic":{"type":"api_key","key":"test"}}`} {
		err := login(dir, claude, "new", false, func(temp string) error {
			if data == "" {
				return errors.New("cancelled")
			}
			put(t, temp, "auth.json", data)
			return nil
		})
		if err == nil {
			t.Fatal("unexpected success")
		}
		if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
			t.Fatal("unexpected write")
		}
	}
}
func TestRecheckNameAfterBrowserAndRespectLocks(t *testing.T) {
	dir := t.TempDir()
	const other = `{"version":1,"active":{},"accounts":{"anthropic":{"new":{"access":"other"}}}}`
	err := login(dir, claude, "new", false, func(temp string) error {
		put(t, dir, "accounts.json", other)
		put(t, temp, "auth.json", `{"anthropic":{"type":"oauth","access":"a","refresh":"r"}}`)
		return nil
	})
	if err == nil || get(t, dir, "accounts.json") != other {
		t.Fatal("overwrote a concurrent login")
	}
	lock := filepath.Join(dir, "auth.json.lock")
	if err := os.Mkdir(lock, 0700); err != nil {
		t.Fatal(err)
	}
	if err := insert(dir, claude, "fresh", []byte(`{}`)); err == nil {
		t.Fatal("ignored lock")
	}
	if _, err := os.Stat(lock); err != nil {
		t.Fatal("removed someone else's lock")
	}
	if _, err := os.Stat(filepath.Join(dir, "accounts.json.lock")); !os.IsNotExist(err) {
		t.Fatal("leaked lock")
	}
}
func TestIsolatedEnvAndInvalidLabels(t *testing.T) {
	got := loginEnv([]string{"Keep=yes", "PI_ACCOUNT_ANTHROPIC=one", "PI_CODING_AGENT_DIR=old", "PI_ACCOUNTS_MIRROR=1"}, "new")
	if !slices.Equal(got, []string{"Keep=yes", "PI_CODING_AGENT_DIR=new", "PI_ACCOUNTS_MIRROR=0"}) {
		t.Fatal(got)
	}
	for _, s := range []string{"", "a b", "../a", "constructor", "__proto__", "abc;exit"} {
		if err := Run([]string{"login", claude, s}, io.Discard); err == nil || err.Error() != usage {
			t.Fatal("accepted invalid label")
		}
	}
}

func TestLinkAPIKeyNeverActivates(t *testing.T) {
	dir := t.TempDir()
	const original = `{"google":{"type":"api_key","key":"existing"}}`
	put(t, dir, "auth.json", original)
	for _, name := range []string{"one", "two"} {
		err := login(dir, "google", name, true, func(temp string) error {
			put(t, temp, "auth.json", `{"google":{"type":"api_key","key":"fixture-`+name+`"}}`)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	p, err := loadProfile(dir)
	if err != nil || p.Accounts["google"]["one"].Key != "fixture-one" || p.Accounts["google"]["two"].Key != "fixture-two" || p.Active["google"] != "" || get(t, dir, "auth.json") != original {
		t.Fatal("keys not isolated")
	}
	for _, bad := range []string{`{"google":{"type":"oauth","access":"mock","refresh":"mock"}}`, `{"google":{"type":"api_key","key":" "}}`, `{"other":{"type":"api_key","key":"mock"}}`} {
		if err := login(dir, "google", "bad", true, func(temp string) error { put(t, temp, "auth.json", bad); return nil }); err == nil {
			t.Fatal("accepted invalid key")
		}
	}
}

func TestRejectAPIKeyArguments(t *testing.T) {
	for _, args := range [][]string{nil, {"login"}, {"login", "google", "work", "--api-key", "secret"}, {"login", "../google", "work", "--api-key"}, {"login", "a;exit", "work", "--api-key"}, {"save", "google", "work", "--api-key"}, {"login", "google", "work", "--api-key=secret"}} {
		if err := Run(args, io.Discard); err == nil || err.Error() != usage {
			t.Fatal("accepted invalid arguments")
		}
	}
}
