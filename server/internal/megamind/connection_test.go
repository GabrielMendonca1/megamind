//go:build testing

package megamind_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

// The server's connector acts as the person who authorized it: its messages
// are the owner's, it controls the owner's sessions and nobody else's, and it
// ends with the membership.
func TestConnectionActsAsItsPerson(t *testing.T) {
	strictAddressing(t)
	a := newOmniTestAPI(t)
	ctx := context.Background()
	mine, _ := a.enroll(t)
	_, mate, other := omniChatPartner(t, a, "mate@example.com", "mate", "Mate laptop")
	_ = mate
	matrixSession(t, a, mine, sessionOne, "mainframe", nil)
	matrixSession(t, a, other, sessionTwo, "mainframe", nil)
	conn := megamind.Connection{ID: "fixture-connection-one", Account: megamind.AccountForTest(a.app, a.user.Id), Client: "Claude"}

	call := func(tool string, args map[string]any) (map[string]any, error) {
		text, err := a.app.Call(ctx, conn, tool, args)
		if err != nil {
			return nil, err
		}
		out := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(text), &out), text)
		return out, nil
	}
	profile, err := a.app.Profile(ctx, conn)
	require.NoError(t, err)
	require.Equal(t, a.user.Id, profile.UserID)
	require.NotEmpty(t, profile.Handle)
	require.NotEmpty(t, profile.Features)
	tools, err := a.app.Tools(ctx, conn)
	require.NoError(t, err)
	names := []string{}
	for _, tool := range tools {
		names = append(names, tool["name"].(string))
	}
	require.Contains(t, names, "send_message")
	require.Contains(t, names, "stop_session")
	require.Contains(t, names, "attachment_upload")

	who, err := a.app.Call(ctx, conn, "list_sessions", nil)
	require.NoError(t, err)
	require.Contains(t, who, sessionOne)
	require.Contains(t, who, sessionTwo)

	_, err = call("send_message", map[string]any{"to": sessionOne, "body": "from the owner's Duet"})
	require.NoError(t, err)
	items := pageItems(a.inbox(t, mine, sessionOne))
	require.Len(t, items, 1)
	require.Equal(t, "person", items[0]["author_kind"], items[0])

	_, err = call("stop_session", map[string]any{"session": sessionTwo})
	failureCode(t, err, "not_your_session")
	_, err = call("stop_session", map[string]any{"session": sessionTwo, "bogus": 1})
	failureCode(t, err, "invalid_request")

	// Its credential is a row of this company and no bearer: nothing sent over
	// HTTP stands for it.
	for _, bearer := range []string{conn.ID, "connection\x00" + conn.ID} {
		require.Equal(t, 401, a.request("POST", "/api/omni/mcp", bearer, omniRPCBody("tools/list", nil)).Code)
	}

	// Removed: refused at once. Back in the company: the person connects again.
	setMember(t, a, a.user, "creator", false)
	_, err = a.app.Call(ctx, conn, "list_sessions", nil)
	failureCode(t, err, "not_a_member")
	setMember(t, a, a.user, "creator", true)
	_, err = a.app.Call(ctx, conn, "list_sessions", nil)
	failureCode(t, err, "unauthenticated")
	conn.ID = "fixture-connection-two"
	_, err = a.app.Call(ctx, conn, "list_sessions", nil)
	require.NoError(t, err)
}

// Ended in this company (its computers page, the grant list of an old mm, the
// server), a connection stays out, also after the cleanup of OAuth clients.
func TestConnectionEndedInACompanyStaysOut(t *testing.T) {
	a := newOmniTestAPI(t)
	ctx := context.Background()
	account := megamind.AccountForTest(a.app, a.user.Id)
	for name, end := range map[string]func(conn megamind.Connection){
		"computers page": func(conn megamind.Connection) {
			for _, row := range omniJSON(t, a.request("GET", "/api/omni/devices", a.token, nil), 200)["items"].([]any) {
				row := row.(map[string]any)
				if strings.Contains(row["label"].(string), conn.Client) {
					a.request("POST", "/api/omni/devices/"+row["id"].(string)+"/revoke", a.token, map[string]any{})
				}
			}
		},
		"grant": func(conn megamind.Connection) {
			for _, row := range omniJSON(t, a.request("GET", "/api/omni/me/operator-grants", a.token, nil), 200)["items"].([]any) {
				row := row.(map[string]any)
				if row["client_label"] == conn.Client {
					require.Equal(t, 204, a.request("DELETE", "/api/omni/me/operator-grants/"+row["id"].(string), a.token, nil).Code)
				}
			}
		},
		"server": func(conn megamind.Connection) { require.NoError(t, a.app.Disconnect(conn)) },
	} {
		t.Run(name, func(t *testing.T) {
			conn := megamind.Connection{ID: "conn-" + uuid.NewString()[:8], Account: account, Client: "Client " + name}
			_, err := a.app.Call(ctx, conn, "list_sessions", nil)
			require.NoError(t, err)
			end(conn)
			_, err = a.app.Call(ctx, conn, "list_sessions", nil)
			failureCode(t, err, "unauthenticated")
			_, err = a.app.DB().NewQuery(`DELETE FROM mm_oauth_clients`).Execute()
			require.NoError(t, err)
			_, err = a.app.Call(ctx, conn, "list_sessions", nil)
			failureCode(t, err, "unauthenticated")
		})
	}
	require.NoError(t, a.app.Disconnect(megamind.Connection{ID: "never-used", Account: account}))
}

// A read of the events that was waiting when the person left answers nothing.
func TestConnectionEventsEndWithTheMembership(t *testing.T) {
	a := newOmniTestAPI(t)
	ctx := context.Background()
	mate, matesDevice, other := omniChatPartner(t, a, "mate@example.com", "mate", "Mate laptop")
	_ = matesDevice
	conn := megamind.Connection{ID: "events", Account: megamind.AccountForTest(a.app, a.user.Id), Client: "Claude"}
	_ = mate
	head, err := a.app.Events(ctx, conn, megamind.EventQuery{})
	require.NoError(t, err)
	type read struct {
		page megamind.EventPage
		err  error
	}
	wait := func() chan read {
		out := make(chan read, 1)
		go func() {
			page, err := a.app.Events(ctx, conn, megamind.EventQuery{After: &head.Cursor, Wait: 10 * time.Second})
			out <- read{page, err}
		}()
		time.Sleep(200 * time.Millisecond)
		return out
	}
	held := wait()
	matrixSession(t, a, other, sessionOne, "mainframe", nil)
	got := <-held
	require.NoError(t, got.err)
	require.Equal(t, "session.status", got.page.Events[0].Kind)
	head.Cursor = got.page.Cursor
	held = wait()
	setMember(t, a, a.user, "creator", false)
	matrixSession(t, a, other, sessionTwo, "mainframe", nil)
	got = <-held
	failureCode(t, got.err, "not_a_member")
	require.Empty(t, got.page.Events)
}

// Who may operate the company's machines, and what is kept of each command.
func TestCompanyMachines(t *testing.T) {
	a := newOmniTestAPI(t)
	account := megamind.AccountForTest(a.app, a.user.Id)
	_, err := a.app.MachineUser(account, false)
	failureCode(t, err, "forbidden")
	user, err := a.app.MachineUser(account, true)
	require.NoError(t, err)
	require.Equal(t, a.user.Id, user)
	t.Setenv("MEGAMIND_VM_MEMBERS", "1")
	_, err = a.app.MachineUser(account, false)
	require.NoError(t, err)
	a.user.Set("role", "readonly")
	require.NoError(t, a.app.Save(a.user))
	_, err = a.app.MachineUser(account, true)
	failureCode(t, err, "forbidden")
	a.user.Set("role", "user")
	require.NoError(t, a.app.Save(a.user))
	setMember(t, a, a.user, "creator", false)
	_, err = a.app.MachineUser(account, true)
	failureCode(t, err, "not_a_member")
	_, err = a.app.MachineUser("acc_nobody", true)
	failureCode(t, err, "not_a_member")
}
