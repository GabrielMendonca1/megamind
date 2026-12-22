//go:build testing

package megamind_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// A failed room lookup refuses the post instead of writing it on the group
// channel.
func TestOmniPrivateRoomLookupFailsClosed(t *testing.T) {
	a := newOmniTestAPI(t)
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, megamind.SmokeRoom, a.user.Email()))
	channel, code := megamind.OmniChatPostToRoomForTest(a.app, a.user, megamind.SmokeRoom, "routed post")
	require.Empty(t, code)
	require.Equal(t, "private:"+a.user.Id+":"+megamind.SmokeRoom, channel)

	_, err := a.app.DB().NewQuery("ALTER TABLE mm_projects RENAME TO mm_projects_unavailable").Execute()
	require.NoError(t, err)
	channel, code = megamind.OmniChatPostToRoomForTest(a.app, a.user, megamind.SmokeRoom, "unrouted post")
	_, restore := a.app.DB().NewQuery("ALTER TABLE mm_projects_unavailable RENAME TO mm_projects").Execute()
	require.NoError(t, restore)
	require.Equal(t, "upstream_unavailable", code, "posted on %q", channel)
	count, err := a.app.CountRecords("items", dbx.HashExp{"body": "unrouted post"})
	require.NoError(t, err)
	require.Zero(t, count)
}

// An await probe re-reads its caller: a role change or operator_off set while
// the await is held stops it before it returns transcript turns.
func TestOmniAwaitRereadsPrincipal(t *testing.T) {
	a := newOmniTestAPI(t)
	_, deviceID := a.enroll(t)
	col, err := a.app.FindCollectionByNameOrId("mm_device_commands")
	require.NoError(t, err)
	command := func() *core.Record {
		r := core.NewRecord(col)
		r.Set("actor", a.user.Id)
		r.Set("device", deviceID)
		r.Set("kind", "transcript")
		r.Set("status", "done")
		r.Set("result", map[string]any{"transcript": []map[string]any{{"role": "user", "text": "held-transcript-secret"}}})
		require.NoError(t, a.app.Save(r))
		return r
	}
	// Records as the await loaded them when the request started.
	user, err := a.app.FindRecordById("users", a.user.Id)
	require.NoError(t, err)
	device, err := a.app.FindRecordById("mm_devices", deviceID)
	require.NoError(t, err)

	first := command()
	item, done := megamind.OmniAwaitCommandForTest(a.app, user, device, first.Id)
	require.True(t, done)
	require.NotEmpty(t, item["turns"], "control: turns while authorized")
	stamped, err := a.app.FindRecordById("mm_device_commands", first.Id)
	require.NoError(t, err)
	require.False(t, stamped.GetDateTime("transcript_purge_at").IsZero(), "the first read is committed before turns are returned")

	fresh, err := a.app.FindRecordById("mm_devices", deviceID)
	require.NoError(t, err)
	fresh.Set("operator_off", true)
	require.NoError(t, a.app.Save(fresh))
	item, done = megamind.OmniAwaitCommandForTest(a.app, user, device, command().Id)
	require.True(t, done)
	require.Equal(t, "forbidden", item["state"])
	require.NotContains(t, fmt.Sprint(item), "held-transcript-secret")

	fresh.Set("operator_off", false)
	require.NoError(t, a.app.Save(fresh))
	role, err := a.app.FindRecordById("users", a.user.Id)
	require.NoError(t, err)
	role.Set("role", "readonly")
	require.NoError(t, a.app.Save(role))
	item, done = megamind.OmniAwaitCommandForTest(a.app, user, device, command().Id)
	require.True(t, done)
	require.Equal(t, "forbidden", item["state"])
	require.NotContains(t, fmt.Sprint(item), "held-transcript-secret")
}

// who keeps every owner's sessions however many sessions another owner has.
func TestOmniWhoPerOwnerSessionLimit(t *testing.T) {
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, other := omniChatPartner(t, a, "quiet-mate@example.com", "quietmate", "Quiet mate laptop")
	omniHello(t, a, other, map[string]any{"session_id": sessionTwo, "label": "Quiet pane"})
	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "label": "Busy pane"})
	omniChatAge(t, a, sessionTwo, 10*time.Minute)
	busy, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionOne})
	require.NoError(t, err)
	for i := 0; i < 450; i++ {
		clone := core.NewRecord(busy.Collection())
		clone.Load(busy.FieldsData())
		clone.Id = ""
		clone.Set("session_id", fmt.Sprintf("00000000-0000-4000-9000-%012d", i))
		clone.Set("label", fmt.Sprintf("Busy pane %d", i))
		require.NoError(t, a.app.Save(clone))
	}
	who := a.tool(t, owner, "list_sessions", map[string]any{})
	raw, err := json.Marshal(who)
	require.NoError(t, err)
	require.Contains(t, string(raw), sessionTwo)
	require.Equal(t, 100, strings.Count(string(raw), "Busy pane"))
}

// When the retention write of a transcript read fails, await does not report
// the command ready and returns no turns: on the first read and after expiry.
func TestOmniAwaitRetentionWriteFailure(t *testing.T) {
	a := newOmniTestAPI(t)
	_, deviceID := a.enroll(t)
	col, err := a.app.FindCollectionByNameOrId("mm_device_commands")
	require.NoError(t, err)
	refuse := true
	hook := a.app.OnRecordUpdate("mm_device_commands").BindFunc(func(e *core.RecordEvent) error {
		if refuse {
			return fmt.Errorf("write refused")
		}
		return e.Next()
	})
	t.Cleanup(func() { a.app.OnRecordUpdate("mm_device_commands").Unbind(hook) })
	user, err := a.app.FindRecordById("users", a.user.Id)
	require.NoError(t, err)
	device, err := a.app.FindRecordById("mm_devices", deviceID)
	require.NoError(t, err)
	for _, purge := range []any{nil, time.Now().Add(-time.Minute)} {
		r := core.NewRecord(col)
		r.Set("actor", a.user.Id)
		r.Set("device", deviceID)
		r.Set("kind", "transcript")
		r.Set("status", "done")
		r.Set("result", map[string]any{"transcript": []map[string]any{{"role": "user", "text": "unretained-transcript"}}})
		if purge != nil {
			r.Set("transcript_purge_at", purge)
		}
		require.NoError(t, a.app.Save(r))
		item, done := megamind.OmniAwaitCommandForTest(a.app, user, device, r.Id)
		require.False(t, done, "purge %v", purge)
		require.NotContains(t, fmt.Sprint(item), "unretained-transcript")
	}
}

// A directory read failure while re-reading the caller is not a denial: the
// probe reports nothing and a later probe retries.
func TestOmniAwaitDirectoryFailureRetries(t *testing.T) {
	a := newOmniTestAPI(t)
	_, deviceID := a.enroll(t)
	col, err := a.app.FindCollectionByNameOrId("mm_device_commands")
	require.NoError(t, err)
	r := core.NewRecord(col)
	r.Set("actor", a.user.Id)
	r.Set("device", deviceID)
	r.Set("kind", "transcript")
	r.Set("status", "done")
	r.Set("result", map[string]any{"transcript": []map[string]any{{"role": "user", "text": "retried-transcript"}}})
	require.NoError(t, a.app.Save(r))
	user, err := a.app.FindRecordById("users", a.user.Id)
	require.NoError(t, err)
	device, err := a.app.FindRecordById("mm_devices", deviceID)
	require.NoError(t, err)
	t.Setenv("MEGAMIND_MEMBER_GATE", "1")
	_, err = a.app.DB().NewQuery("ALTER TABLE mm_members RENAME TO mm_members_unavailable").Execute()
	require.NoError(t, err)
	item, done := megamind.OmniAwaitCommandForTest(a.app, user, device, r.Id)
	_, err = a.app.DB().NewQuery("ALTER TABLE mm_members_unavailable RENAME TO mm_members").Execute()
	require.NoError(t, err)
	require.False(t, done, "%v", item)
	item, done = megamind.OmniAwaitCommandForTest(a.app, user, device, r.Id)
	require.True(t, done)
	require.NotEmpty(t, item["turns"])
}

// A failed read of the caller's user record is not a denial either.
func TestOmniAwaitUserReadFailureRetries(t *testing.T) {
	a := newOmniTestAPI(t)
	_, deviceID := a.enroll(t)
	col, err := a.app.FindCollectionByNameOrId("mm_device_commands")
	require.NoError(t, err)
	r := core.NewRecord(col)
	r.Set("actor", a.user.Id)
	r.Set("device", deviceID)
	r.Set("kind", "transcript")
	r.Set("status", "done")
	r.Set("result", map[string]any{"transcript": []map[string]any{{"role": "user", "text": "user-read-transcript"}}})
	require.NoError(t, a.app.Save(r))
	user, err := a.app.FindRecordById("users", a.user.Id)
	require.NoError(t, err)
	device, err := a.app.FindRecordById("mm_devices", deviceID)
	require.NoError(t, err)
	_, err = a.app.DB().NewQuery("ALTER TABLE users RENAME TO users_unavailable").Execute()
	require.NoError(t, err)
	item, done := megamind.OmniAwaitCommandForTest(a.app, user, device, r.Id)
	_, err = a.app.DB().NewQuery("ALTER TABLE users_unavailable RENAME TO users").Execute()
	require.NoError(t, err)
	require.False(t, done, "%v", item)
	item, done = megamind.OmniAwaitCommandForTest(a.app, user, device, r.Id)
	require.True(t, done)
	require.NotEmpty(t, item["turns"])
}

// A failed OAuth grant read while re-reading the caller is retried, not a
// denial.
func TestOmniAwaitOAuthGrantReadFailureRetries(t *testing.T) {
	t.Setenv("OMNI_PUBLIC_URL", "https://mainframe.example")
	a := newOmniTestAPI(t)
	_, err := megamind.SmokeOAuthTokenForTest(a.app, a.user.Email())
	require.NoError(t, err)
	device, err := a.app.FindFirstRecordByFilter("mm_devices", "owner = {:o} && source = 'oauth'", dbx.Params{"o": a.user.Id})
	require.NoError(t, err)
	client, err := a.app.FindRecordById("mm_oauth_clients", device.GetString("oauth_client"))
	require.NoError(t, err)
	grants, err := a.app.FindCollectionByNameOrId("mm_operator_grants")
	require.NoError(t, err)
	grant := core.NewRecord(grants)
	grant.Set("actor", a.user.Id)
	grant.Set("oauth_client_id", client.GetString("client_id"))
	grant.Set("scopes", []string{"read"})
	grant.Set("expires_at", time.Now().Add(time.Hour))
	require.NoError(t, a.app.Save(grant))
	col, err := a.app.FindCollectionByNameOrId("mm_device_commands")
	require.NoError(t, err)
	r := core.NewRecord(col)
	r.Set("actor", a.user.Id)
	r.Set("oauth_client_id", client.GetString("client_id"))
	r.Set("kind", "transcript")
	r.Set("status", "done")
	r.Set("result", map[string]any{"transcript": []map[string]any{{"role": "user", "text": "oauth-transcript"}}})
	require.NoError(t, a.app.Save(r))
	user, err := a.app.FindRecordById("users", a.user.Id)
	require.NoError(t, err)
	_, err = a.app.DB().NewQuery("ALTER TABLE mm_operator_grants RENAME TO mm_operator_grants_unavailable").Execute()
	require.NoError(t, err)
	item, done := megamind.OmniAwaitCommandForTest(a.app, user, device, r.Id)
	_, err = a.app.DB().NewQuery("ALTER TABLE mm_operator_grants_unavailable RENAME TO mm_operator_grants").Execute()
	require.NoError(t, err)
	require.False(t, done, "%v", item)
	item, done = megamind.OmniAwaitCommandForTest(a.app, user, device, r.Id)
	require.True(t, done)
	require.NotEmpty(t, item["turns"])
}
