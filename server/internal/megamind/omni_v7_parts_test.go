//go:build testing

package megamind_test

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestOmniV7DesktopIngressChecksHarnessAndWholeDraft(t *testing.T) {
	t.Setenv("MEGAMIND_DESKTOP_HUMAN_INGRESS_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "draft-review@example.com", "draft-review", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Legacy desktop marker", "note": "Desktop inbox; no agent execution"})
	omniHello(t, a, sender, map[string]any{"session_id": sessionTwo, "label": "Actual desktop", "harness": "desktop"})
	const marker = "synthetic-draft-secret"
	t.Setenv("MEGAMIND_SECRET_VALUES", marker)
	args := map[string]any{"session_id": sessionOne, "to": "@draft-review", "body": "Review fixture", "request_id": requestIDOne, "human": true, "hold_when_offline": true}
	require.Equal(t, "forbidden", a.toolError(t, sender, "send", args))
	args["session_id"], args["ask"] = sessionTwo, map[string]any{"title": marker}
	require.Equal(t, "secret_detected", a.toolError(t, sender, "send", args))
	omniHello(t, a, bob, map[string]any{"session_id": chatSessionEnzoNew, "label": "Recipient agent"})
	require.Empty(t, a.tool(t, bob, "read", map[string]any{"session_id": chatSessionEnzoNew})["items"])
}

func TestOmniV7MixedVersionDeviceLegacyDelivery(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "legacy-device-target@example.com", "legacy-device-target", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender agent"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Legacy receiver"})
	receiver, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:id}", dbx.Params{"id": sessionTwo})
	require.NoError(t, err)
	send := func(id string) map[string]any {
		return a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "device:" + receiver.GetString("device"), "body": "Legacy device work", "request_id": id})
	}
	first := send(requestIDOne)
	require.Equal(t, sessionTwo, first["delivery"].(map[string]any)["session_id"])
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	omniHello(t, a, bob, map[string]any{"session_id": chatSessionEnzoNew, "label": "Patched receiver", "agent_protocol": "v7"})
	// Ensure the unpatched client wins on this device instead of relying on
	// millisecond timestamps from successive hellos to differ.
	receiver.Set("last_seen", time.Now().Add(time.Second))
	require.NoError(t, a.app.Save(receiver))
	require.Equal(t, sessionTwo, send(requestIDTwo)["delivery"].(map[string]any)["session_id"])
	patched := a.tool(t, bob, "read", map[string]any{"session_id": chatSessionEnzoNew, "cursor": ""})
	require.Empty(t, patched["items"])
	legacy := a.tool(t, bob, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	require.Len(t, legacy["items"], 2)
}

func TestOmniV7AckWaitingForWriterCannotCommitExpiredLease(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "lease-target@example.com", "lease-target", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender agent", "agent_protocol": "v7"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "Lease fixture", "request_id": requestIDOne})
	batch := a.tool(t, bob, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	require.Len(t, batch["items"], 1)
	started := make(chan struct{})
	var response *httptest.ResponseRecorder
	done := make(chan struct{})
	require.NoError(t, a.app.RunInTransaction(func(tx core.App) error {
		// Keep this transaction's writer open beyond the shortened lease.
		deadline := time.Now().Add(200 * time.Millisecond)
		if _, err := tx.DB().NewQuery("UPDATE mm_inbox_intake SET expires_at={:at}").Bind(dbx.Params{"at": deadline.UTC().Format("2006-01-02 15:04:05.000Z")}).Execute(); err != nil {
			return err
		}
		go func() {
			defer close(done)
			close(started)
			response = a.request("POST", "/api/omni/mcp", bob, omniCall("acknowledge", map[string]any{"session_id": sessionTwo, "cursor": batch["cursor"]}))
		}()
		<-started
		time.Sleep(time.Until(deadline) + 30*time.Millisecond)
		return nil
	}))
	<-done
	ack := omniToolPayload(t, omniJSON(t, response, 200))
	require.Equal(t, "fenced", ack["intake"].([]any)[0].(map[string]any)["state"])
}
