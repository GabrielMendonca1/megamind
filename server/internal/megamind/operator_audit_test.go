//go:build testing

package megamind_test

import (
	"fmt"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// The audit says which session was acted on, from which, also when nothing
// but a message went there.
func TestOperatorAuditNamesTheTarget(t *testing.T) {
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "label": "Target session"})
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, "open close speak read attach"))
	omniHello(t, a, duet, map[string]any{"session_id": sessionTwo, "harness": "desktop", "idle": true, "label": "The agent's own"})
	a.tool(t, duet, "steer_session", map[string]any{"session_id": sessionTwo, "session": "Target session", "input": "hello"})
	a.tool(t, duet, "send_message", map[string]any{"session_id": sessionTwo, "to": "@" + a.user.GetString("handle"), "body": "12345", "project": "home"})
	a.tool(t, duet, "stop_session", map[string]any{"session_id": sessionTwo, "session": sessionOne})
	a.toolFailure(t, duet, "steer_session", map[string]any{"session_id": sessionTwo, "session": "nobody", "input": "hello"})
	rows, err := a.app.FindRecordsByFilter("mm_operator_audit", "actor = {:a}", "at", 0, 0, dbx.Params{"a": a.user.Id})
	require.NoError(t, err)
	got := []string{}
	for _, r := range rows {
		require.Equal(t, sessionTwo, r.GetString("via_session"))
		got = append(got, fmt.Sprint(r.GetString("action"), " ", r.GetString("target_session"), " ", r.GetInt("size"), " ", r.GetBool("ok")))
	}
	require.Equal(t, []string{"steer_session " + sessionOne + " 0 true", "send_message " + sessionOne + " 5 true", "stop_session " + sessionOne + " 0 true", "steer_session  0 false"}, got)
}

// Work for a person's home belongs to no project, whoever asks and however.
func TestHomeAskHasNoProject(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	omniChatPartner(t, a, "bob@example.com", "bob", "Bob laptop")
	omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "label": "In a project", "project_id": "mainframe"})
	for tool, args := range map[string]map[string]any{
		"delegate_task": {"title": "t", "body": "b"}, "send_message": {"body": "b", "ask": true},
	} {
		for project, want := range map[string]string{"home": "", "mainframe": "mainframe"} {
			args["session_id"], args["to"], args["project"] = sessionOne, "@bob", project
			r, err := a.app.FindRecordById("items", fmt.Sprint(a.tool(t, pi, tool, args)["id"]))
			require.NoError(t, err)
			require.Equal(t, want, r.GetString("project"), tool+" "+project)
		}
	}
}
