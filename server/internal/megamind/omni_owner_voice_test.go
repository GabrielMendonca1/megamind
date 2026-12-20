//go:build testing

package megamind_test

import (
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

// A reply to a session that has ended reaches its heir: the owner's live
// session of the same project; with none, it keeps the address and waits
// (never a dead end, never another project).
func TestOmniReplyToEndedSessionGoesToHeir(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	_, _, danilo := omniChatPartner(t, a, "voice-partner@example.com", "voicepartner", "Partner laptop")
	omniHello(t, a, gabriel, map[string]any{"session_id": sessionOne, "label": "Old session"})
	omniHello(t, a, danilo, map[string]any{"session_id": sessionTwo, "label": "Partner session"})
	root := a.tool(t, gabriel, "send_message", map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "Check your machine", "request_id": requestIDOne})
	a.tool(t, gabriel, "bye", map[string]any{"session_id": sessionOne, "summary": "Done"})
	omniChatAge(t, a, sessionOne, 2*time.Hour)
	reply := a.tool(t, danilo, "send_message", map[string]any{"session_id": sessionTwo, "to": sessionOne, "reply_to": root["id"], "body": "Checked", "request_id": requestIDTwo})
	stored, err := megamind.LegacyRecordForTest(a.app, "mm_messages", reply["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "session", stored.GetString("to_kind"))
	require.Equal(t, sessionOne, stored.GetString("to_value"), "no heir yet: it waits on the ended session's address")
	require.Equal(t, "held", reply["delivery"].(map[string]any)["state"])

	// The owner's next session of that project inherits it.
	omniHello(t, a, gabriel, map[string]any{"session_id": coreSessionTwin, "label": "New session"})
	stored, err = megamind.LegacyRecordForTest(a.app, "mm_messages", reply["id"].(string))
	require.NoError(t, err)
	require.Equal(t, coreSessionTwin, stored.GetString("to_value"))
	items := pageItems(a.inbox(t, gabriel, coreSessionTwin))
	require.Len(t, items, 1)
	require.Equal(t, "Checked", items[0]["body"])
}
