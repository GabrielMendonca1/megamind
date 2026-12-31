package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/api"
	"megamind/node/internal/channels"
	"megamind/node/internal/engine"
	"megamind/node/internal/fake"
	"megamind/node/internal/paths"
	"megamind/node/internal/presence"
	"megamind/node/internal/workview"
)

// pressed opens one page as the loop does, presses keys, and keeps what logins print. It gives back the last screen.
func pressed(t *testing.T, tab workview.Tab, out *bytes.Buffer, keys ...string) string {
	t.Helper()
	app := workview.NewApp([]string{""}, 0, func(int) (*workview.Company, []workview.Tab) {
		return &workview.Company{}, []workview.Tab{tab}
	})
	settle := func() string {
		if app.Due() {
			if work := app.Load(t.Context()); work != nil {
				work()()
			}
		}
		return app.Draw(100, 40)
	}
	screen := settle()
	for _, key := range keys {
		switch act := app.Key(key).(type) {
		case workview.Aside:
			app.Do(t.Context(), act)()()
		case workview.InTerminal:
			app.Ran(act(t.Context(), strings.NewReader("\n"), out))
		}
		screen = settle()
	}
	return screen
}

func has(t *testing.T, screen string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(screen, w) {
			t.Fatalf("no %q in\n%s", w, screen)
		}
	}
}

func fakeHome(t *testing.T) string {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixtures")
	}
	home := t.TempDir()
	t.Setenv("PATH", home+":/usr/bin:/bin")
	for _, k := range []string{"HOME", "PI_CODING_AGENT_DIR"} {
		t.Setenv(k, home)
	}
	for _, k := range []string{"MEGAMIND_ACCOUNT", "SSH_CONNECTION", "SUDO_USER"} {
		t.Setenv(k, "")
	}
	t.Setenv("MEGAMIND_VAULT", "file")
	personTerminal(t, true)
	return home
}

func program(t *testing.T, home, name, script string) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(home, name), []byte("#!/bin/sh\n"+script), 0o700))
}

func TestAccountsPageConnects(t *testing.T) {
	home := fakeHome(t)
	t.Setenv("SSH_CONNECTION", "10.0.0.1 5000 10.0.0.2 22") // the hive's computer
	program(t, home, "gh", `echo "$*" >> "$HOME/gh-log"
case "$2" in status) test -f "$HOME/gh-ok";; login) echo 'device code';; setup-git) >"$HOME/gh-ok";; esac`)
	program(t, home, "agent", `echo "$*" >> "$HOME/agent-log"
exit 1`) // it stops before it changes an account
	must(t, os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"anthropic":{"type":"oauth","access":"secret"}}`), 0o600))
	var out bytes.Buffer
	page := accountsPage(paths.New(home))
	screen := pressed(t, page, &out)
	has(t, screen, "Claude     connected", "ChatGPT    not connected", "GitHub     not connected", "WhatsApp   not connected", "Gmail      not connected")
	screen = pressed(t, page, &out, "g", "down", "down", "down", "enter")
	has(t, screen, "GitHub     connected")
	screen = pressed(t, page, &out, "up", "enter", "t", "w", "o", "space", "w", "o", "enter")
	has(t, screen, "Name this ChatGPT login", "one word") // it says so before a browser opens
	screen = pressed(t, page, &out, "esc", "enter", "paste:company", "enter")
	has(t, screen, "ChatGPT    not connected", "did not finish")
	has(t, out.String(), "device code", "Press enter to go back to mm.")
	if strings.Contains(screen+out.String(), "secret") {
		t.Error("a login is on the screen")
	}
	for file, want := range map[string]string{"gh-log": "auth login --hostname github.com --git-protocol https --web\nauth setup-git", "agent-log": "auth login openai-codex --no-browser"} {
		got, err := os.ReadFile(filepath.Join(home, file))
		if err != nil || !strings.Contains(string(got), want) {
			t.Fatal(file, string(got), err)
		}
	}
}

// The person never types a name: they choose the chat, then the project.
func TestAccountsPageAllowsAndStops(t *testing.T) {
	home := fakeHome(t)
	site := fake.New()
	t.Cleanup(site.Close)
	site.Members[docAcc] = []string{"arca", "omni"}
	for _, slug := range site.Members[docAcc] {
		site.Names[slug], site.Projects[slug] = slug, []map[string]any{{"id": "shop"}}
	}
	e, layout := startDaemon(t, site)
	_, done, err := e.StartLogin(t.Context(), "", true)
	must(t, err)
	must(t, <-done)
	for _, slug := range site.Members[docAcc] {
		_, err := e.MapProject(docAcc, slug, "shop", t.TempDir())
		must(t, err)
	}
	dir := filepath.Join(layout.State, "channels", docAcc, "whatsapp")
	must(t, os.MkdirAll(dir, 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "allowed.json"), []byte(`[]`), 0o600))
	program(t, home, "wacli", `case "$*" in
*"auth status"*) echo '{"success":true,"data":{"authenticated":true}}' ;;
*"chats list"*) echo '{"success":true,"data":[{"JID":"551199@s.whatsapp.net","Name":"Family"},{"JID":"1203@g.us","Name":"Omni team"}]}' ;;
*) echo '{"success":true,"data":{}}' ;;
esac`)
	allowed := func() string {
		raw, err := os.ReadFile(filepath.Join(dir, "allowed.json"))
		must(t, err)
		return string(raw)
	}
	var out bytes.Buffer
	at := []string{"G", "up", "enter"} // WhatsApp
	page := func(keys ...string) string { return pressed(t, accountsPage(layout), &out, append(at, keys...)...) }
	screen := page("enter", "down", "enter", "down", "enter")
	if got := allowed(); !strings.Contains(got, `"company":"omni"`) || !strings.Contains(got, "1203@g.us") || strings.Contains(got, "551199") {
		t.Fatalf("%s\n%s", got, screen)
	}
	has(t, screen, "omni/shop may read “Omni team” now.", "read by omni/shop")
	page("G", "enter", "enter") // the first answer changes nothing
	page("G", "enter", "esc")
	page("down", "enter", "enter")
	if !strings.Contains(allowed(), "1203@g.us") {
		t.Fatal("going back took the permission away")
	}
	page("G", "enter", "down", "enter")
	if got := allowed(); got != "[]" {
		t.Fatal(got)
	}
	has(t, page("down", "enter", "down", "enter"), "WhatsApp   not connected")
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

// The page has the names of chats, and an Agent can open a terminal of its own.
func TestAccountsPageIsNotForAnAgent(t *testing.T) {
	home := fakeHome(t)
	t.Setenv("CLAUDECODE", "1")
	var out bytes.Buffer
	screen := pressed(t, accountsPage(paths.New(home)), &out)
	has(t, screen, "not for an Agent")
	if strings.Contains(screen, "WhatsApp") {
		t.Error(screen)
	}
}

func TestDroppedFile(t *testing.T) {
	for in, want := range map[string]string{`/tmp/my\ file.json`: "/tmp/my file.json", "'/tmp/a b'": "/tmp/a b", `"C:\a b"`: `C:\a b`, `C:\a`: `C:\a`} {
		if got := dropped(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
	if err := channels.GoogleFile("/nowhere"); err == nil {
		t.Error("took a file that is not there")
	}
}

// What the chip signs is what the server gets, word for word.
func TestSetHiveIsSigned(t *testing.T) {
	var got map[string]any
	mm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/companies/omni/hive" || json.NewDecoder(r.Body).Decode(&got) != nil {
			t.Error(r.URL.Path)
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer mm.Close()
	key, dir := presence.Key{Blob: "b", Public: "p"}, t.TempDir()
	signed, reason := "", ""
	a := &approver{client: &api.Client{Endpoint: api.Endpoint{URL: mm.URL}, HTTP: mm.Client()}, account: "acc", layout: paths.Layout{State: dir},
		company: engine.CompanyView{Slug: "omni", Name: "Omni", Features: []string{"hive_v1", "hive_v2"}},
		sign: func(_ context.Context, _ string, _ presence.Key, why string, message []byte) (string, error) {
			signed, reason = string(message), why
			return "sig", nil
		}}
	to := workview.HiveSet{Device: "vm", Model: "a/one", Reviewer: "b/two", LookMinutes: 30, On: true}
	now := time.Date(2026, 12, 31, 13, 0, 0, 0, time.FixedZone("", -3*3600))
	all := workview.Overview{Device: "mac", ApprovalKey: keyCode(key), Hive: &workview.Hive{Computers: []workview.HiveComputer{{ID: "vm", Label: "omni-vm"}}}}
	if err := a.setHive(t.Context(), all, to, now); !errors.Is(err, errNoApprovalKey) || got != nil {
		t.Fatal("without a key", err)
	}
	raw, _ := json.Marshal(key)
	must(t, os.WriteFile(a.keyFile(), raw, 0o600))
	must(t, a.setHive(t.Context(), all, to, now))
	if want := "megamind hive v1\nomni\nmac\nvm\na/one\nb/two\n30\n2026-12-31T16:00:00Z"; signed != want {
		t.Errorf("%q", signed)
	}
	set, _ := got["set"].(map[string]any)
	if got["signature"] != "sig" || got["time"] != "2026-12-31T16:00:00Z" || set["device"] != "vm" || set["model"] != "a/one" || set["reviewer"] != "b/two" || set["look_minutes"] != 30.0 || set["on"] != true {
		t.Errorf("%v", got)
	}
	has(t, reason, "Omni", "a/one", "b/two")
}
