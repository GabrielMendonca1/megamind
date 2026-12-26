package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"megamind/node/internal/mcp"
	"megamind/node/internal/remote"
)

// A personal session (folder outside every company project) calling a company
// hub leaves no presence there: no hello, the call carries the device's own
// hub session, and presence or inbox tools are refused.
func TestPersonalSessionCallsHubAsDeviceWithoutPresence(t *testing.T) {
	h, _, _ := proxyHarness(t)
	ctx := context.Background()
	id := mcp.NewUUID()
	opened, err := h.e.OpenSession(ctx, SessionOpen{ID: id, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	if opened.Company != "" || opened.Hub.State != "local_only" {
		t.Fatalf("personal session opened as %+v", opened)
	}
	h.e.mu.Lock()
	device := remote.PersonalSessionIDFor(h.e.st.Accounts[accA].Devices["lumen"].DeviceID, id)
	h.e.mu.Unlock()
	args := map[string]json.RawMessage{"session_id": jsonString(id)}
	reply, err := h.e.MCPHub(ctx, "lumen", "tools/call", mcp.CallParams{Name: "who", Arguments: args})
	if err != nil || len(reply.Error) > 0 {
		t.Fatalf("who: %v %s", err, reply.Error)
	}
	var hellos, calls []map[string]any
	h.site.Lock(func() {
		for _, d := range h.site.Devices {
			if d.Slug == "lumen" {
				hellos = append(hellos, d.Hellos...)
				calls = append(calls, d.Calls["who"]...)
			}
		}
	})
	for _, hello := range hellos {
		if hello["session_id"] == id {
			t.Fatalf("personal session registered on the company hub: %v", hello)
		}
	}
	if len(calls) != 1 || calls[0]["session_id"] != device || calls[0]["_meta"] == nil {
		t.Fatalf("who did not run as the device identity: %v (device %s)", calls, device)
	}
	if string(args["session_id"]) != `"`+id+`"` {
		t.Fatal("caller arguments were modified")
	}
	if ident, _ := h.e.SessionIdentity(ctx, id); ident.Hubs["lumen"].State != "" {
		t.Fatalf("personal session recorded a hub state: %+v", ident.Hubs)
	}
	for _, refused := range []mcp.CallParams{
		{Name: "hello", Arguments: args},
		{Name: "bye", Arguments: args},
		{Name: "command_result", Arguments: args},
	} {
		reply, err := h.e.MCPHub(ctx, "lumen", "tools/call", refused)
		var te *remote.ToolError
		if _, failed, _ := remote.ToolPayload(reply.Result); err == nil && !failed || err != nil && !(errors.As(err, &te) && te.Code == "personal_session") {
			t.Fatalf("%s from a personal session was not refused: %v %s", refused.Name, err, reply.Result)
		}
	}
	// The inbox of a personal session is its own identity's.
	if _, err := h.e.MCPHub(ctx, "lumen", "tools/call", mcp.CallParams{Name: "read", Arguments: args}); err != nil {
		t.Fatal(err)
	}
	// Deliveries read the hubs it used: replies reach this session.
	if got := h.e.sessionCompanies(ctx, id); len(got) != 1 || got[0] != "lumen" {
		t.Fatalf("delivery hubs: %v", got)
	}
	// Closing the session closes its identity on the hubs it used.
	if err := h.e.CloseSession(ctx, id); err != nil {
		t.Fatal(err)
	}
	var byes []map[string]any
	h.site.Lock(func() {
		for _, d := range h.site.Devices {
			byes = append(byes, d.Calls["bye"]...)
		}
	})
	if len(byes) != 1 || byes[0]["session_id"] != device {
		t.Fatalf("personal bye: %v", byes)
	}
}

// A session in a company project keeps registering on its own hub.
func TestCompanySessionStillMirrors(t *testing.T) {
	h, _, _ := proxyHarness(t)
	id := openMappedSession(t, h)
	args := map[string]json.RawMessage{"session_id": jsonString(id)}
	if _, err := h.e.MCPHub(context.Background(), "lumen", "tools/call", mcp.CallParams{Name: "who", Arguments: args}); err != nil {
		t.Fatal(err)
	}
	var calls []map[string]any
	h.site.Lock(func() {
		for _, d := range h.site.Devices {
			calls = append(calls, d.Calls["who"]...)
		}
	})
	if len(calls) != 1 || calls[0]["session_id"] != id {
		t.Fatalf("company session call changed identity: %v", calls)
	}
}
