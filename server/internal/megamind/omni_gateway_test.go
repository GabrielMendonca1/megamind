//go:build testing

package megamind_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOmniHelloAcceptsGeminiAndAntigravity(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	for i, harness := range []string{"gemini", "antigravity"} {
		t.Run(harness, func(t *testing.T) {
			id := []string{"01000000-0000-4000-8000-000000000005", "01000000-0000-4000-8000-000000000006"}[i]
			reply := a.guardedTool(t, token, "hello", map[string]any{"session_id": id, "project_id": "mainframe", "label": harness + " session", "harness": harness, "agent_protocol": "v7"})
			require.NotContains(t, reply["result"].(map[string]any), "isError", reply)
			require.Equal(t, harness, omniToolPayload(t, reply)["session"].(map[string]any)["harness"])
		})
	}
}
