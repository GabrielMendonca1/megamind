//go:build testing

package megamind_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// docs/directory-contract.md, "One permission rule (omniCan)": session control
// is decided the same way for every client. Starting, steering and stopping the
// sessions of workers is session control.

// thirdTry calls a tool and says whether it was refused, with its code.
func (c *workCase) thirdTry(token, session, name string, args map[string]any) (code string) {
	c.t.Helper()
	args["session_id"] = session
	raw := omniJSON(c.t, c.mcpCall(token, name, args), 200)
	if raw["result"].(map[string]any)["isError"] != true {
		return "accepted"
	}
	return omniToolPayload(c.t, raw)["error"].(map[string]any)["code"].(string)
}

// The person turned session control off for this computer.
func TestThirdOperatorOffStillRunsWorkers(t *testing.T) {
	c := newWorkCase(t)
	require.Equal(t, 200, c.request("PUT", "/api/omni/devices/"+c.device+"/operator", c.token, map[string]any{"enabled": false}).Code)
	require.Equal(t, "forbidden", c.thirdTry(c.credential, c.chat, "start_session", map[string]any{"project": "mainframe", "prompt": "Look"}))
	got := c.thirdTry(c.credential, c.chat, "start_workers", map[string]any{"project": "mainframe", "goal": "The totals are right", "workers": []any{reads("Look")}})
	assert.NotEqual(t, "accepted", got)
	assert.Empty(t, c.take(), "a session starts on a computer where session control is off")
}

// A connector to which the person granted no control of sessions.
func TestThirdConnectorWithoutGrantControlsWorkers(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("Look"))
	r := c.begun()["Look"]
	running := c.opens(r)
	client, approve, _ := operatorConsent(t, c.omniTestAPI)
	token := operatorRedeem(t, c.omniTestAPI, client, approve(c.token, ""))
	mine := uuid.NewString()
	omniHello(t, c.omniTestAPI, token, map[string]any{"session_id": mine, "harness": "desktop", "idle": true, "label": "Megamind broker"})
	require.Equal(t, "scope_missing", c.thirdTry(token, mine, "steer_session", map[string]any{"session": running, "input": "Use cents"}))
	require.Equal(t, "scope_missing", c.thirdTry(token, mine, "stop_session", map[string]any{"session": running}))

	assert.NotEqual(t, "accepted", c.thirdTry(token, mine, "correct_workers", map[string]any{"task": task, "text": "Use cents"}))
	assert.Empty(t, c.news(r, 0), "mm gives this to the live session as a correction it must follow")
	assert.NotEqual(t, "accepted", c.thirdTry(token, mine, "end_workers", map[string]any{"task": task, "status": "cancelled"}))
	assert.Equal(t, "in_progress", c.state(r.id), "the live session was stopped")
	c.sweep(time.Now())
}
