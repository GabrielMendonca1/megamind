//go:build testing

package megamind

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestItemStateMachine(t *testing.T) {
	cases := []struct {
		kind, from, to string
		by             itemRole
		result         string
		ok             bool
		reason         string
	}{
		{itemAsk, stateOpen, stateDone, roleRecipient, "42", true, ""},
		{itemAsk, stateOpen, stateDone, roleRecipient, " ", false, "result_required"},
		{itemAsk, stateOpen, stateFailed, roleRecipient, "", false, "result_required"},
		{itemAsk, stateOpen, stateAccepted, roleRecipient, "", true, ""},
		{itemAsk, stateAccepted, stateDone, roleRecipient, "", true, ""},
		{itemAsk, stateAccepted, stateDeclined, roleRecipient, "", false, "transition"},
		{itemAsk, stateOpen, stateCancelled, roleRecipient, "", false, "forbidden"},
		{itemAsk, stateOpen, stateCancelled, roleSender, "", true, ""},
		{itemAsk, stateInProgress, stateCancelled, roleSender, "", true, ""},
		{itemAsk, stateOpen, stateDone, roleSender, "x", false, "forbidden"},
		{itemAsk, stateOpen, stateExpired, roleRecipient, "", false, "forbidden"},
		{itemAsk, stateAccepted, stateExpired, roleSweep, "", true, ""},
		{itemAsk, stateDone, stateFailed, roleRecipient, "x", false, "closed"},
		{itemAsk, stateExpired, stateDone, roleRecipient, "x", false, "closed"},
		{itemCommand, stateOpen, stateDone, roleRecipient, "", true, ""},
		{itemCommand, stateOpen, stateInProgress, roleRecipient, "", true, ""},
		{itemClaim, stateOpen, stateDone, roleRecipient, "", true, ""},
		{itemClaim, stateOpen, stateCancelled, roleSender, "", true, ""},
	}
	for _, c := range cases {
		ok, reason := itemMayTransition(c.kind, c.from, c.to, c.by, c.result)
		require.Equal(t, c.ok, ok, "%s %s->%s", c.kind, c.from, c.to)
		require.Equal(t, c.reason, reason, "%s %s->%s", c.kind, c.from, c.to)
	}
	for _, state := range []string{stateDone, stateFailed, stateDeclined, stateCancelled, stateExpired} {
		require.True(t, itemTerminal(state), state)
	}
	require.Equal(t, "sent", itemWireState(itemAsk, stateOpen))
	require.Equal(t, "queued", itemWireState(itemCommand, stateOpen))
	require.Equal(t, "taken_over", itemWireState(itemClaim, stateCancelled))
	for _, kind := range []string{itemAsk, itemCommand, itemClaim} {
		for _, state := range []string{stateOpen, stateInProgress, stateDone, stateCancelled} {
			require.Equal(t, state, itemStateFromWire(kind, itemWireState(kind, state)))
		}
	}
}

func TestItemReceiptsAndEvents(t *testing.T) {
	c, err := Open(t.TempDir(), Settings{Slug: "omni", Name: "Omni", URL: "https://mainframe.example"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	app := c.app
	r, err := itemNew(app, itemMessage)
	require.NoError(t, err)
	itemSetAddress(r, "session", "11111111-1111-4111-8111-111111111111", "owner1")
	r.Set("body", "hi")
	r.Set("client_id", itemClient("s1", "req"))
	itemSetData(r, "steer_mode", "followup", "empty", "")
	require.NoError(t, app.Save(r))
	kind, value := itemAddress(r)
	require.Equal(t, "session", kind)
	require.Equal(t, "11111111-1111-4111-8111-111111111111", value)
	require.Equal(t, "followup", itemDataString(r, "steer_mode"))
	require.NotContains(t, itemData(r), "empty")
	found, err := itemByClient(app, "", "s1:req")
	require.Error(t, err)
	require.Nil(t, found)
	require.Equal(t, "req", itemRequestID(r))

	require.NoError(t, receiptEnsure(app, r.Id, "owner1", ""))
	require.NoError(t, receiptEnsure(app, r.Id, "owner1", "ignored")) // idempotent
	rc, ok := receiptOf(app, r.Id, "owner1")
	require.True(t, ok)
	require.Empty(t, rc.Read)
	require.False(t, itemRead(app, r))
	now := time.Now()
	require.NoError(t, receiptRead(app, r.Id, "owner1", "s9", now))
	require.True(t, itemRead(app, r))
	rc, _ = receiptOf(app, r.Id, "owner1")
	require.Equal(t, "s9", rc.Session)
	require.NotEmpty(t, rc.Delivered)

	head, _ := eventsHead(app)
	changed := eventsChanged(app)
	eventAppend(app, itemEvent{Kind: "inbox.message", Item: r.Id, Audience: []string{"p:owner1", "d:dev1", "d:dev1", "d:"}, Hint: "message", Data: map[string]any{"id": r.Id}})
	select {
	case <-changed:
	default:
		t.Fatal("append did not wake waiters")
	}
	next, pruned := eventsHead(app)
	require.Equal(t, head+1, next)
	require.Equal(t, head, pruned)
	hints, err := eventHints(app, head, "dev1", "", 10)
	require.NoError(t, err)
	require.Len(t, hints, 1)
	require.Equal(t, "message", hints[0].Hint)
	require.Equal(t, r.Id, hints[0].Item)
	hints, err = eventHints(app, head, "dev2", "", 10)
	require.NoError(t, err)
	require.Empty(t, hints)
	require.Equal(t, " p:owner1 d:dev1 ", eventAudience([]string{"p:owner1", "d:dev1", "d:dev1", "d:"}))
	require.True(t, eventsWait(app, head, time.Now().Add(time.Second), nil))
	require.False(t, eventsWait(app, next, time.Now().Add(50*time.Millisecond), nil))
}
