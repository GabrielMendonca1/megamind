//go:build testing

package megamind_test

import (
	"strings"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// Intake eligibility: which sessions may take a person's items, and the
// receipt that commits one copy. Ported onto send_message and read_inbox.

// Without an eligible (v7) session the person's old pinned session still
// takes the item; once an eligible session has read it, a later pinned
// eligible session takes the offer and the first one's receipt is fenced;
// the winner's receipt commits, idempotently.
// (TestOmniCommsInboxRequiresReportedCapability; its desktop half is gone
// with the desktop's MCP inbox)
func TestPortedIntakeEligibilityAndFencing(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "target@example.com", "target", "Recipient device")
	require.Contains(t, omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session", "agent_protocol": "v7"})["features"], "inbox_eligible_only")
	presence := func(id string, extra map[string]any) {
		args := map[string]any{"session_id": id, "label": "Recipient session"}
		for key, value := range extra {
			args[key] = value
		}
		omniHello(t, a, receiver, args)
	}
	presence(chatSessionEnzoOld, map[string]any{"inbox_pin": true})
	sent := a.send(t, sender, sessionOne, map[string]any{"to": "@target", "body": "Inbox election", "request_id": omniUUIDn(401)})
	require.Equal(t, "queued", sent["delivery"].(map[string]any)["state"])
	require.Equal(t, chatSessionEnzoOld, sent["delivery"].(map[string]any)["session_id"], "no eligible session: the old pinned one")
	// The old session lets go (unpinned): the newer eligible session is elected and offered it.
	presence(chatSessionEnzoOld, map[string]any{"inbox_pin": false})
	presence(chatSessionEnzoNew, map[string]any{"agent_protocol": "v7"})
	first := a.inbox(t, receiver, chatSessionEnzoNew)
	require.Equal(t, []any{"chat:" + sent["id"].(string)}, refsOf(pageItems(first)))
	// Its offer lapses unread; the old session, pinned again, takes it.
	_, err := a.app.DB().NewQuery("UPDATE receipts SET lease_until = '2000-01-01 00:00:00.000Z' WHERE item = {:m}").Bind(dbx.Params{"m": sent["id"]}).Execute()
	require.NoError(t, err)
	presence(chatSessionEnzoOld, map[string]any{"agent_protocol": "v7", "inbox_pin": true})
	second := a.inbox(t, receiver, chatSessionEnzoOld)
	require.Len(t, pageItems(second), 1)
	require.NotEqual(t, first["cursor"], second["cursor"])
	require.Equal(t, "fenced", a.receipt(t, receiver, chatSessionEnzoNew, first)["intake"].([]any)[0].(map[string]any)["state"])
	committed := a.receipt(t, receiver, chatSessionEnzoOld, second)
	require.Equal(t, "committed", committed["intake"].([]any)[0].(map[string]any)["state"])
	require.Equal(t, committed["intake"], a.receipt(t, receiver, chatSessionEnzoOld, second)["intake"])
	require.Empty(t, pageItems(a.inbox(t, receiver, chatSessionEnzoOld)))
}

// An old item from an author who has left is skipped: the device's (v7)
// session takes only the valid item and commits it.
// (TestOmniV7IntakeSkipsRemovedAuthorAndOldDeviceSession; stamped parts,
// which kept a pre-v7 session of the device out, were the v7 envelope's)
func TestPortedIntakeSkipsRemovedAuthorAndOldSession(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	removed, _, removedDevice := omniChatPartner(t, a, "removed-author@example.com", "removed-author", "Removed laptop")
	_, _, receiver := omniChatPartner(t, a, "intake-receiver@example.com", "intake-receiver", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Current sender", "agent_protocol": "v7"})
	omniHello(t, a, removedDevice, map[string]any{"session_id": chatSessionEnzoOld, "label": "Removed sender", "agent_protocol": "v7"})
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Patched receiver", "agent_protocol": "v7"})
	target, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = '"+sessionTwo+"'")
	require.NoError(t, err)
	to := "device:" + target.GetString("device")
	stale := a.send(t, removedDevice, chatSessionEnzoOld, map[string]any{"to": to, "body": "Removed sender work", "request_id": requestIDOne})
	_, err = a.app.DB().NewQuery("UPDATE items SET created = '2020-01-01 00:00:00.000Z' WHERE id = {:id}").Bind(dbx.Params{"id": strings.TrimPrefix(stale["id"].(string), "direct:")}).Execute()
	require.NoError(t, err)
	removed.Set("role", "")
	require.NoError(t, a.app.Save(removed))
	sent := a.send(t, sender, sessionOne, map[string]any{"to": to, "body": "Valid work", "request_id": requestIDTwo})
	taker := sent["delivery"].(map[string]any)["session_id"].(string)
	require.Equal(t, sessionTwo, taker)
	page := a.inbox(t, receiver, taker)
	require.Equal(t, []string{"Valid work"}, itemBodies(pageItems(page)))
	receipt := a.receipt(t, receiver, taker, page)
	if intake, ok := receipt["intake"].([]any); ok {
		require.Equal(t, "committed", intake[0].(map[string]any)["state"])
	}
	require.Empty(t, pageItems(a.inbox(t, receiver, taker)), "the removed author's old item never comes")
}

// A Claude Code session behind the ARCA runtime guard may declare v7 (and
// hidden); without the guard it is refused; the pinned guarded session wins
// a person item, and a later hello without the declaration falls back to
// the legacy election instead of holding. (TestOmniV7GuardedClaudeCodeIsEligible)
func TestPortedGuardedClaudeCodeIsEligible(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "cc-target@example.com", "cc-target", "Recipient device")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	claude := map[string]any{"session_id": sessionTwo, "harness": "claude-code", "project_id": "mainframe", "label": "Claude Code", "agent_protocol": "v7", "inbox_pin": true}
	require.Equal(t, "invalid_request", a.toolError(t, receiver, "hello", claude))
	hidden := map[string]any{"session_id": chatSessionEnzoNew, "harness": "codex", "project_id": "mainframe", "label": "Codex personal", "agent_protocol": "v7", "hidden": true}
	require.Equal(t, "invalid_request", a.toolError(t, receiver, "hello", hidden))
	require.NotContains(t, a.guardedTool(t, receiver, "hello", claude)["result"].(map[string]any), "isError")
	require.NotContains(t, a.guardedTool(t, receiver, "hello", hidden)["result"].(map[string]any), "isError")
	sent := a.send(t, sender, sessionOne, map[string]any{"to": "@cc-target", "body": "Person item", "request_id": omniUUIDn(901)})
	require.Equal(t, sessionTwo, sent["delivery"].(map[string]any)["session_id"], "the explicitly pinned guarded Claude Code session wins")
	page := a.inbox(t, receiver, sessionTwo)
	require.Len(t, pageItems(page), 1)
	ref := pageItems(page)[0]["reply_ref"].(string)
	require.Equal(t, "committed", a.receipt(t, receiver, sessionTwo, page)["intake"].([]any)[0].(map[string]any)["state"])
	reply := a.send(t, receiver, sessionTwo, map[string]any{"to": "@omni-user", "reply_to": strings.TrimPrefix(ref, "chat:"), "body": "Typed reply", "request_id": omniUUIDn(902)})
	require.NotEmpty(t, reply["id"])
	delete(claude, "agent_protocol")
	a.tool(t, receiver, "hello", claude)
	again := a.send(t, sender, sessionOne, map[string]any{"to": "@cc-target", "body": "Second item", "request_id": omniUUIDn(903)})
	require.Equal(t, "queued", again["delivery"].(map[string]any)["state"])
	require.Equal(t, sessionTwo, again["delivery"].(map[string]any)["session_id"])
}
