package mcp

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestStdioBindsSpaceWorkToConnectionSession(t *testing.T) {
	own := "01000000-0000-4000-8000-000000000001"
	other := "01000000-0000-4000-8000-000000000002"
	call := func(name, session string) ([]byte, Reply) {
		args := map[string]any{"goal": "x"}
		if session != "" {
			args["session_id"] = session
		}
		return bindStdioCall(request{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "tools/call", Params: raw(map[string]any{"name": name, "arguments": args})}, own)
	}
	for _, name := range []string{"space_work", "space_work_list"} {
		if _, reply := call(name, other); !strings.Contains(string(reply.Result), "not_your_session") {
			t.Fatalf("%s with a foreign session: %s", name, reply.Result)
		}
		for _, session := range []string{"", own} {
			body, reply := call(name, session)
			if reply.Result != nil || reply.Error != nil || !strings.Contains(string(body), own) {
				t.Fatalf("%s bound call: %s %+v", name, body, reply)
			}
		}
	}
	// Other tools keep their existing answer.
	if _, reply := call("send", other); !strings.Contains(string(reply.Result), "session_closed") {
		t.Fatalf("send: %s", reply.Result)
	}
	if !slices.Contains(hubTools, "space_work") || !slices.Contains(hubTools, "space_work_list") {
		t.Fatal("space tools are not forwarded to the hub")
	}
}
