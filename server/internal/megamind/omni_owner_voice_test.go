//go:build testing

package megamind_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A reply to a session that has ended reaches its owner, not a dead address.
func TestOmniReplyToEndedSessionGoesToOwner(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	_, _, danilo := omniChatPartner(t, a, "voice-partner@example.com", "voicepartner", "Partner laptop")
	omniHello(t, a, gabriel, map[string]any{"session_id": sessionOne, "label": "Old session"})
	omniHello(t, a, danilo, map[string]any{"session_id": sessionTwo, "label": "Partner session"})
	root := a.tool(t, gabriel, "send", map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "Check your machine", "request_id": requestIDOne})
	a.tool(t, gabriel, "bye", map[string]any{"session_id": sessionOne, "summary": "Done"})
	omniChatAge(t, a, sessionOne, 2*time.Hour)
	reply := a.tool(t, danilo, "send", map[string]any{"session_id": sessionTwo, "to": sessionOne, "reply_to": root["id"], "body": "Checked", "request_id": requestIDTwo})
	stored, err := a.app.FindRecordById("mm_messages", reply["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "actor", stored.GetString("to_kind"))
	require.Equal(t, a.user.Id, stored.GetString("to_value"))
}
