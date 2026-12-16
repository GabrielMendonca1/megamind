//go:build testing

package megamind_test

import (
	"testing"
	"time"

	"github.com/pocketbase/dbx"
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

// Claude Duet with a live owner grant speaks as the owner in the owner's
// sessions: the item is labelled as the person, without the broker's label.
func TestOmniOwnerGrantSpeaksAsOwner(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "agent_protocol": "v7", "label": "Owner Pi"})
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, ""))
	omniHello(t, a, duet, map[string]any{"session_id": sessionTwo, "harness": "desktop", "idle": true, "label": "Megamind broker"})
	_, err := a.app.DB().Insert("mm_operator_grants", dbx.Params{"id": "ownervoice00001", "actor": a.user.Id, "oauth_client_id": client, "scopes": `["owner"]`, "expires_at": "2099-01-01 00:00:00.000Z"}).Execute()
	require.NoError(t, err)
	a.tool(t, duet, "send", map[string]any{"v7": map[string]any{"session_id": sessionTwo, "request_id": requestIDOne, "to": "session:" + sessionOne, "body": "Run the tests"}})
	items := a.tool(t, pi, "read", map[string]any{"session_id": sessionOne, "cursor": ""})["items"].([]any)
	require.Len(t, items, 1)
	item := items[0].(map[string]any)
	require.Equal(t, "person", item["author_kind"])
	require.NotContains(t, item, "author_label")
	require.NotContains(t, item, "from_label")
	from := item["from"].(map[string]any)
	require.NotContains(t, from, "label")
	require.Equal(t, "person", from["kind"])
}
