//go:build testing

package megamind_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// TestSecurityS0V8AwaitAuthz verifies S0.2: v8 await enforces operator_off and
// transcript_purge_at just like omniOperatorStatus.
func TestSecurityS0V8AwaitAuthz(t *testing.T) {
	a := newOmniTestAPI(t)
	token, deviceID := a.enroll(t)

	// Create a completed transcript command belonging to a.user.
	col, err := a.app.FindCollectionByNameOrId("mm_device_commands")
	require.NoError(t, err)
	cmdRec := core.NewRecord(col)
	cmdRec.Set("actor", a.user.Id)
	cmdRec.Set("oauth_client_id", "")
	cmdRec.Set("device", deviceID)
	cmdRec.Set("kind", "transcript")
	cmdRec.Set("status", "done")
	cmdRec.Set("result", map[string]any{"transcript": []map[string]any{{"role": "user", "text": "secret-transcript-s02"}}})
	require.NoError(t, a.app.Save(cmdRec))

	// Turn off operator control on this device -> v8 await MUST refuse the command.
	dev, err := a.app.FindRecordById("mm_devices", deviceID)
	require.NoError(t, err)
	dev.Set("operator_off", true)
	require.NoError(t, a.app.Save(dev))

	errPayload := a.v8Error(t, token, "wait_for", map[string]any{"ids": []string{cmdRec.Id}, "timeout_s": 0})
	require.Equal(t, "not_found", errPayload["code"])

	// Re-enable operator control, but mark transcript_purge_at in the past -> no turns leaked.
	dev.Set("operator_off", false)
	require.NoError(t, a.app.Save(dev))
	cmdRec.Set("transcript_purge_at", time.Now().Add(-time.Minute))
	require.NoError(t, a.app.Save(cmdRec))

	res, _ := a.v8(t, token, "wait_for", map[string]any{"ids": []string{cmdRec.Id}, "timeout_s": 0})
	rawRes, err := json.Marshal(res)
	require.NoError(t, err)
	require.NotContains(t, string(rawRes), "secret-transcript-s02")
}
