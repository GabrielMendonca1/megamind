//go:build testing

package megamind_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A reply to a session that has ended reaches its heir: the owner's live
// session of the same project; with none, it keeps the address and waits
// (never a dead end, never another project).
func TestOmniReplyToEndedSessionGoesToHeir(t *testing.T) {
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	_, _, danilo := omniChatPartner(t, a, "voice-partner@example.com", "voicepartner", "Partner laptop")
	omniHello(t, a, gabriel, map[string]any{"session_id": sessionOne, "label": "Old session"})
	omniHello(t, a, danilo, map[string]any{"session_id": sessionTwo, "label": "Partner session"})
	root := a.tool(t, gabriel, "send_message", map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "Check your machine", "request_id": requestIDOne})
	a.tool(t, gabriel, "bye", map[string]any{"session_id": sessionOne, "summary": "Done"})
	omniChatAge(t, a, sessionOne, 2*time.Hour)
	reply := a.tool(t, danilo, "send_message", map[string]any{"session_id": sessionTwo, "to": sessionOne, "reply_to": root["id"], "body": "Checked", "request_id": requestIDTwo})
	require.Equal(t, sessionOne, a.stored(t, "message", reply["id"]).GetString("to_session"), "no heir yet: it waits on the ended session's address")
	require.Equal(t, "held", reply["delivery"].(map[string]any)["state"])

	// The owner's next session of that project inherits it.
	omniHello(t, a, gabriel, map[string]any{"session_id": coreSessionTwin, "label": "New session"})
	require.Equal(t, coreSessionTwin, a.stored(t, "message", reply["id"]).GetString("to_session"))
	items := pageItems(a.inbox(t, gabriel, coreSessionTwin))
	require.Len(t, items, 1)
	require.Equal(t, "Checked", items[0]["body"])
}
