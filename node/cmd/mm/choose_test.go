package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"megamind/node/internal/channels"
	"megamind/node/internal/paths"
)

// typed is a chooser whose person presses these keys, one read for each |.
func typed(keys string, out *bytes.Buffer) *chooser {
	in := chunks(strings.Split(keys, "|"))
	return &chooser{keys: keyReader{in: &in}, out: out, size: func() (int, int, bool) { return 80, 12, true }, raw: func() (func(), error) { return func() {}, nil }}
}

func TestChooserPicks(t *testing.T) {
	names := []string{"Customers", "Family", "Omni team", "Customers"}
	for keys, want := range map[string]int{"\r": 0, "\x1b[B\x1b[B\r": 2, "\x1b[A\r": 0, "omni\r": 2, "xyz\r\x7f\x7f\x7ffam\r": 1, "cust\x1b[B\r": 3, "\x1b[6~\r": 3, "\x1b": -1, "om|\x1b|\x1b[B\r": 1} {
		if got, err := typed(keys, new(bytes.Buffer)).pick("Which?", names); got != want || err != nil {
			t.Errorf("%q: %d %v, want %d", keys, got, err, want)
		}
	}
	if _, err := typed("\x03", new(bytes.Buffer)).pick("Which?", names); !errors.Is(err, errLeft) {
		t.Error(err)
	}
	var out bytes.Buffer
	if _, err := typed("\r", &out).pick("Which?", []string{"a\x1b]0;evil\x07\x1b[2Jb"}); err != nil || strings.Contains(out.String(), "\x1b]0") || strings.Contains(out.String(), "\x1b[2J") {
		t.Errorf("%v: a name moved the terminal: %q", err, out.String())
	}
	if text, err := typed("/tmp/my\\ file.json\r", new(bytes.Buffer)).line("File?"); err != nil || dropped(text) != "/tmp/my file.json" {
		t.Error(text, err)
	}
	if dropped("'/tmp/a b'") != "/tmp/a b" || dropped(`"C:\a b"`) != `C:\a b` || dropped(`C:\a`) != `C:\a` {
		t.Error("dropped")
	}
}

// The person never types a name: they choose the chat, then the project.
func TestChannelsMenuAllowsAndStops(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the wacli here is a shell script")
	}
	home := t.TempDir()
	t.Setenv("PATH", home+":/usr/bin:/bin")
	const account = "acc_abcdefghijklmnopqrst"
	layout := paths.New(home)
	dir := filepath.Join(layout.State, "channels", account, "whatsapp")
	must(t, os.MkdirAll(dir, 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "allowed.json"), []byte(`[]`), 0o600))
	const wacli = `#!/bin/sh
case "$*" in
*"auth status"*) echo '{"success":true,"data":{"authenticated":true}}' ;;
*"chats list"*) echo '{"success":true,"data":[{"JID":"551199@s.whatsapp.net","Name":"Family"},{"JID":"1203@g.us","Name":"Omni team"}]}' ;;
*) echo '{"success":true,"data":{}}' ;;
esac
`
	must(t, os.WriteFile(filepath.Join(home, "wacli"), []byte(wacli), 0o700))
	c := channels.Client{Layout: layout, Account: account, Projects: []channels.Project{{Server: "s", Person: "p", Company: "omni", Key: "shop"}, {Server: "s", Person: "p", Company: "arca", Key: "shop"}}}
	allowed := func() string {
		raw, err := os.ReadFile(filepath.Join(dir, "allowed.json"))
		must(t, err)
		return string(raw)
	}
	var out bytes.Buffer
	// Let a project read a chat, the team, omni/shop. Then leave.
	must(t, channelsMenu(context.Background(), c, typed("\r|team\r|\x1b[B\r|\x03", &out), &out, false))
	if got := allowed(); !strings.Contains(got, `"company":"omni"`) || !strings.Contains(got, "1203@g.us") || strings.Contains(got, "551199") {
		t.Fatalf("%s\n%s", got, out.String())
	}
	if !strings.Contains(out.String(), `omni/shop may read "Omni team"`) {
		t.Error(out.String())
	}
	// Going back changes nothing, nor does the first answer about disconnecting.
	must(t, channelsMenu(context.Background(), c, typed("stop\r|\x1b|disc\r|\r|\x03", &out), &out, false))
	if !strings.Contains(allowed(), "1203@g.us") {
		t.Fatal("going back took the permission away")
	}
	must(t, channelsMenu(context.Background(), c, typed("stop\r|\r|\x03", &out), &out, false))
	if got := allowed(); got != "[]" {
		t.Fatal(got)
	}
	must(t, channelsMenu(context.Background(), c, typed("disc\r|yes\r|\x03", &out), &out, false))
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestChooserGivesChildTheTerminal(t *testing.T) {
	in := chunks{"\r", "sign-in code", "\x1b"}
	c := newChooser(&in, nil)
	c.out = new(bytes.Buffer)
	c.raw = func() (func(), error) { return func() {}, nil }
	if at, err := c.pick("Connect?", []string{"Yes"}); at != 0 || err != nil {
		t.Fatal(at, err)
	}
	child := make([]byte, 32)
	if n, _ := in.Read(child); string(child[:n]) != "sign-in code" {
		t.Fatal("chooser took the child's keys")
	}
	if at, err := c.pick("Again?", []string{"Yes"}); at != -1 || err != nil {
		t.Fatal(at, err)
	}
}
