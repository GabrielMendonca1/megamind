//go:build testing

package megamind_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOmniAgentRawAccessIsOwnerOnly(t *testing.T) {
	a := newOmniTestAPI(t)
	mine, _ := a.enroll(t)
	_, peer, peerDevice := omniChatPartner(t, a, "peer@example.com", "peer", "Peer laptop")
	register := func(token, session string) {
		a.tool(t, token, "hello", map[string]any{"session_id": session, "project_id": "mainframe", "harness": "pi", "label": "Agent access test"})
	}
	register(mine, sessionOne)
	register(peerDevice, sessionTwo)
	register(peerDevice, chatSessionEnzoOld)
	hidden, err := a.app.FindFirstRecordByData("mm_agents", "session_id", chatSessionEnzoOld)
	require.NoError(t, err)
	hidden.Set("hidden", true)
	require.NoError(t, a.app.Save(hidden))
	public, err := a.app.FindFirstRecordByData("mm_agents", "session_id", sessionTwo)
	require.NoError(t, err)
	for _, collection := range []string{"mm_agents", "omni_agents", "arca_agents"} {
		t.Run(collection, func(t *testing.T) {
			path := "/api/collections/" + collection + "/records"
			list := omniJSON(t, a.request("GET", path, a.token, nil), 200)["items"].([]any)
			require.Len(t, list, 1)
			require.Equal(t, sessionOne, list[0].(map[string]any)["session_id"])
			for _, id := range []string{public.Id, hidden.Id} {
				omniJSON(t, a.request("GET", path+"/"+id, peer, nil), 200)
				require.Equal(t, 404, a.request("GET", path+"/"+id, a.token, nil).Code)
				for _, method := range []string{"PATCH", "DELETE"} {
					require.Equal(t, 403, a.request(method, path+"/"+id, a.token, nil).Code)
				}
			}
			require.Equal(t, 403, a.request("POST", path, a.token, nil).Code)
		})
	}
	t.Run("realtime", func(t *testing.T) {
		owner := omniRealtimeSubscriptions(t, a, peer, "mm_agents/*", "mm_agents/"+hidden.Id, "mm_agents/"+public.Id)
		other := omniRealtimeSubscriptions(t, a, a.token, "mm_agents/*", "mm_agents/"+hidden.Id, "mm_agents/"+public.Id)
		hidden.Set("label", "Updated hidden agent")
		require.NoError(t, a.app.Save(hidden))
		public.Set("label", "Updated public agent")
		require.NoError(t, a.app.Save(public))
		// Owner events also verify both realtime subscription types are active.
		register(mine, sessionOne)
		require.Eventually(t, func() bool { return len(omniRealtimeData(t, owner)) >= 5 }, 3*time.Second, 10*time.Millisecond)
		require.Eventually(t, func() bool { return len(omniRealtimeData(t, other)) >= 2 }, 3*time.Second, 10*time.Millisecond)
		for _, event := range omniRealtimeData(t, other) {
			if record, ok := event["record"].(map[string]any); ok {
				require.Equal(t, sessionOne, record["session_id"])
			}
		}
	})
	t.Run("presence projection", func(t *testing.T) {
		items := omniFlatSessions(a.tool(t, mine, "list_sessions", map[string]any{}))
		require.Len(t, items, 2)
		for _, item := range items {
			require.NotEqual(t, chatSessionEnzoOld, item.(map[string]any)["session_id"])
			require.NotContains(t, item, "collectionId")
		}
	})
}
