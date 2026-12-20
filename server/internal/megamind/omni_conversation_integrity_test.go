//go:build testing

package megamind_test

import (
	"github.com/pocketbase/dbx"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOmniReadDMReportsActualRecipient(t *testing.T) {
	a := newOmniTestAPI(t)
	one, _ := a.enroll(t)
	_, _, two := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	omniHello(t, a, one, map[string]any{"session_id": sessionOne, "label": "First session"})
	omniHello(t, a, two, map[string]any{"session_id": sessionTwo, "label": "Second session"})
	outgoing := a.tool(t, one, "send_message", map[string]any{"session_id": sessionOne, "to": "@enzo", "body": "Outgoing", "request_id": requestIDOne})
	incoming := a.tool(t, two, "send_message", map[string]any{"session_id": sessionTwo, "to": "@omni-user", "body": "Incoming", "request_id": requestIDTwo})
	items := a.tool(t, one, "read_inbox", map[string]any{"session_id": sessionOne, "with": "@enzo"})["items"].([]any)
	require.Len(t, items, 2)
	recipients := map[any]any{}
	for _, item := range items {
		entry := item.(map[string]any)
		recipients[entry["id"]] = entry["to"]
	}
	require.Equal(t, "@enzo", recipients[outgoing["id"]])
	require.Equal(t, "@omni-user", recipients[incoming["id"]])
}

func TestOmniReadConversationKeyset(t *testing.T) {
	a := newOmniTestAPI(t)
	one, _ := a.enroll(t)
	two, _ := a.enrollLabeled(t, "Second device")
	omniHello(t, a, one, map[string]any{"session_id": sessionOne, "label": "First session"})
	omniHello(t, a, two, map[string]any{"session_id": sessionTwo, "label": "Second session"})
	for _, thread := range []string{sessionTwo, "#omni"} {
		t.Run(thread, func(t *testing.T) {
			ids := []string{}
			for i := 0; i < 4; i++ {
				args := map[string]any{"session_id": sessionOne, "to": thread, "body": "Page item", "request_id": omniUUIDn(601 + i)}
				table := "mm_messages"
				if thread == "#omni" {
					table = "mm_chat_messages"
				} else if i%2 == 0 {
					table = "mm_requests"
					args["ask"] = true
				}
				id := a.tool(t, one, "send_message", args)["id"].(string)
				_, err := a.app.DB().Update(table, map[string]any{"created": "2026-01-01 00:00:00.000Z"}, dbx.HashExp{"id": id}).Execute()
				require.NoError(t, err)
				ids = append(ids, id)
			}
			if thread != "#omni" {
				// Same created: messages before asks, each in insertion order.
				ids = []string{ids[1], ids[3], ids[0], ids[2]}
			}
			// The conversation reads in that order (read_inbox with has no
			// since/limit window: the keyset order is the whole order).
			got := []string{}
			for _, item := range a.tool(t, one, "read_inbox", map[string]any{"session_id": sessionOne, "with": thread})["items"].([]any) {
				got = append(got, item.(map[string]any)["id"].(string))
			}
			require.Equal(t, ids, got)
		})
	}
}

// PocketBase ids are random: rows written in the same millisecond must still
// read in insertion order, and paging by ID must neither skip nor repeat.
func TestOmniReadSameCreatedKeyset(t *testing.T) {
	a := newOmniTestAPI(t)
	one, _ := a.enroll(t)
	omniHello(t, a, one, map[string]any{"session_id": sessionOne, "label": "First session"})
	ids := []string{}
	for i := 0; i < 7; i++ {
		id := a.tool(t, one, "send_message", map[string]any{"session_id": sessionOne, "to": "#omni", "body": "Same instant", "request_id": omniUUIDn(701 + i)})["id"].(string)
		_, err := a.app.DB().Update("mm_chat_messages", map[string]any{"created": "2026-01-01 00:00:00.000Z"}, dbx.HashExp{"id": id}).Execute()
		require.NoError(t, err)
		ids = append(ids, id)
	}
	got := []string{}
	for _, item := range a.tool(t, one, "read_inbox", map[string]any{"session_id": sessionOne, "with": "#omni"})["items"].([]any) {
		got = append(got, item.(map[string]any)["id"].(string))
	}
	require.Equal(t, ids, got, "same created: insertion order")
}
