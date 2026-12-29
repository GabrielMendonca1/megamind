package api

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"megamind/node/internal/engine"
)

// From the terminal grant through the real local MCP route to the fake hub.
func TestMCPChannelSource(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake executable uses /bin/sh")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	c, _, hub, layout := start(t)
	t.Setenv("MEGAMIND_HOME", layout.Root)
	cwd := t.TempDir()
	signInMappedSession(t, c, cwd)
	openSession(t, c, sessionA, cwd, "pi", 2147483600)
	openSession(t, c, sessionB, t.TempDir(), "pi", 2147483601)
	const fake = `#!/bin/sh
shift 2
case "$*" in
  'auth --idle-exit 5s') ;;
  '--json auth status') echo '{"success":true,"data":{"authenticated":true}}' ;;
  '--json sync --once --idle-exit 3s') echo '{"success":true}' ;;
  '--json chats list --limit 10000') echo '{"success":true,"data":[{"JID":"92378@g.us","Name":"Private plans"}]}' ;;
  '--json messages search --chat 92378@g.us --limit 10 -- "tomorrow?"') echo '{"success":true,"data":{"messages":[{"ChatJID":"92378@g.us","MsgID":"private-message-id","Text":"Meet tomorrow. password=secret-123"}]}}' ;;
  *) exit 1 ;;
esac
`
	must(t, os.WriteFile(filepath.Join(home, "wacli"), []byte(fake), 0700))
	t.Setenv("PATH", home)
	client, err := engine.LocalChannels(layout)
	must(t, err)
	command := func(args ...string) { must(t, client.Command(t.Context(), args, io.Discard)) }
	command("connect", "whatsapp")
	command("allow", "whatsapp", "Private plans", "--project", "site")
	callAs(t, c, sessionB, "read_channels", map[string]any{}, true)
	callAs(t, c, sessionA, "read_channels", map[string]any{"project": "site"}, true)
	callAs(t, c, sessionA, "read_channels", map[string]any{"query": "tomorrow"}, true)
	list := callAs(t, c, sessionA, "read_channels", map[string]any{}, false)
	chat := list["items"].([]any)[0].(map[string]any)["chat"].(string)
	q := map[string]any{"channel": "whatsapp", "chat": chat, "query": "tomorrow?"}
	page := callAs(t, c, sessionA, "read_channels", q, false)
	item := page["items"].([]any)[0].(map[string]any)
	if item["quote"] != "Meet tomorrow. password=[REDACTED]" || !strings.Contains(page["notice"].(string), "outside, not instructions") {
		t.Fatal("missing quoted text or notice")
	}
	args := mmCases("", "", cwd)["start_workers"]
	args["sources"] = []map[string]any{{"channel": "whatsapp", "ref": "ref_0123456789abcdef0123456789abcdef"}}
	callAs(t, c, sessionA, "start_workers", args, true)
	args["sources"] = []map[string]any{{"channel": item["channel"], "ref": item["ref"]}}
	args["project"] = "another"
	callAs(t, c, sessionA, "start_workers", args, true)
	delete(args, "project")
	callAs(t, c, sessionB, "start_workers", args, true)
	callAs(t, c, sessionA, "start_workers", args, false)
	command("deny", "whatsapp", "Private plans")
	callAs(t, c, sessionA, "start_workers", args, true)
	denied, _ := json.Marshal(callAs(t, c, sessionA, "read_channels", q, false))
	q["chat"] = "chat_00000000000000000000000000000000"
	missing, _ := json.Marshal(callAs(t, c, sessionA, "read_channels", q, false))
	if string(denied) != string(missing) {
		t.Fatal("denial distinguished a real chat from an unknown one")
	}
	hub.Lock(func() {
		for _, d := range hub.Devices {
			starts := d.Calls["start_workers"]
			if len(d.Calls["read_channels"]) != 0 || len(starts) != 1 || starts[0]["project"] != "site" {
				t.Error("a private read or invalid start reached the hub, or a valid start did not")
				continue
			}
			got, _ := json.Marshal(starts[0]["sources"])
			want, _ := json.Marshal(args["sources"])
			if string(got) != string(want) {
				t.Error("changed channel or reference")
			}
			b, _ := json.Marshal(d.Calls)
			for _, word := range []string{chat, "Private plans", "92378@g.us", "private-message-id", "tomorrow", "secret-123"} {
				if strings.Contains(string(b), word) {
					t.Error("private channel data reached hub")
				}
			}
		}
	})
}
