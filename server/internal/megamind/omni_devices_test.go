//go:build testing

package megamind_test

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestOmniDeviceRevocationAndCurrentRoleAfterInitialization(t *testing.T) {
	a := newOmniTestAPI(t)
	token, deviceID := a.enroll(t)
	omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("initialize", map[string]any{})), 200)

	// The role is re-read on every call, never cached by initialize.
	a.user.Set("role", "readonly")
	require.NoError(t, a.app.Save(a.user))
	presence := map[string]any{"session_id": "af2b15d0-7cf2-4dd2-933f-a28413f2df31", "project_id": "project-one", "harness": "pi", "label": "Real task checkpoint"}
	require.Equal(t, "forbidden", a.toolError(t, token, "hello", presence))
	// readonly still reads.
	a.tool(t, token, "list_projects", map[string]any{})

	// readonly may still enroll and revoke its own devices.
	_, secondID := a.enroll(t)
	require.NotEqual(t, deviceID, secondID)
	omniJSON(t, a.request("POST", "/api/omni/devices/"+deviceID+"/revoke", a.token, nil), 200)
	omniJSON(t, a.request("POST", "/api/omni/devices/"+deviceID+"/revoke", a.token, nil), 200)
	for _, method := range []string{"initialize", "ping", "tools/list", "notifications/initialized"} {
		omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody(method, map[string]any{})), 401)
	}
	omniJSON(t, a.request("GET", "/api/omni/events", token, nil), 401)
}

func TestOmniDeviceEnrollmentConcurrencyAndHashOnly(t *testing.T) {
	a := newOmniTestAPI(t)
	second, err := beszelTests.CreateUserWithRole(a.app, "competitor@example.com", "password123", "user")
	require.NoError(t, err)
	secondToken, err := second.NewAuthToken()
	require.NoError(t, err)
	token, start := a.startEnrollment(t)
	require.Equal(t, "https://mainframe.example/companies/omni/devices", start["verification_uri"])
	require.Len(t, start["user_code"], 12)
	require.Equal(t, float64(5), start["poll_interval_seconds"])
	inspected := omniJSON(t, a.request("POST", "/api/omni/devices/enrollments/inspect", a.token, map[string]any{"user_code": start["user_code"]}), 200)
	require.Equal(t, "Engineering laptop", inspected["label"])
	require.Equal(t, "pending", inspected["status"])
	omniJSON(t, a.request("POST", "/api/omni/devices/enrollments/approve", a.token, map[string]any{"user_code": start["user_code"], "confirm": false}), 400)
	var wg sync.WaitGroup
	responses := make([]*httptest.ResponseRecorder, 2)
	for i, auth := range []string{a.token, secondToken} {
		wg.Add(1)
		go func(i int, auth string) {
			defer wg.Done()
			responses[i] = a.request("POST", "/api/omni/devices/enrollments/approve", auth, map[string]any{"user_code": start["user_code"], "confirm": true})
		}(i, auth)
	}
	wg.Wait()
	require.ElementsMatch(t, []int{200, 409}, []int{responses[0].Code, responses[1].Code})
	devices, err := a.app.FindAllRecords("mm_devices")
	require.NoError(t, err)
	require.Len(t, devices, 1)
	owner := a.user.Id
	if responses[1].Code == 200 {
		owner = second.Id
	}
	require.Equal(t, owner, devices[0].GetString("owner"))
	enrollment, err := a.app.FindRecordById("mm_device_enrollments", start["enrollment_id"].(string))
	require.NoError(t, err)
	require.Equal(t, omniHashTest(token), enrollment.GetString("credential_hash"))
	require.Equal(t, omniHashTest(start["user_code"].(string)), enrollment.GetString("code_hash"))
	for _, record := range []*core.Record{enrollment, devices[0]} {
		b, err := record.MarshalJSON()
		require.NoError(t, err)
		require.NotContains(t, string(b), token)
		require.NotContains(t, string(b), start["user_code"])
	}
	pollPath := "/api/omni/devices/enrollments/" + enrollment.Id + "/poll"
	omniJSON(t, a.request("POST", pollPath, omniSecretTest(t), nil), 401)
	poll := omniJSON(t, a.request("POST", pollPath, token, nil), 200)
	require.Equal(t, "approved", poll["status"])
	require.Equal(t, devices[0].Id, poll["device_id"])
	require.NotContains(t, poll, "token")
	require.WithinDuration(t, time.Now().Add(365*24*time.Hour), devices[0].GetDateTime("expires_at").Time(), 5*time.Second)
	for _, name := range []string{"mm_devices", "mm_device_enrollments"} {
		col, err := a.app.FindCollectionByNameOrId(name)
		require.NoError(t, err)
		require.Nil(t, col.ListRule)
		require.Nil(t, col.ViewRule)
		require.Nil(t, col.CreateRule)
		require.Nil(t, col.UpdateRule)
		require.Nil(t, col.DeleteRule)
		require.Equal(t, 404, a.request("GET", "/api/collections/"+name+"/records", a.token, nil).Code)
	}
}

func TestOmniDeviceExpiryDenyRateLimitsAndOwnership(t *testing.T) {
	t.Run("expiry and denied", func(t *testing.T) {
		a := newOmniTestAPI(t)
		token, start := a.startEnrollment(t)
		id := start["enrollment_id"].(string)
		enrollment, err := a.app.FindRecordById("mm_device_enrollments", id)
		require.NoError(t, err)
		enrollment.Set("expires_at", time.Now().Add(-time.Second))
		require.NoError(t, a.app.Save(enrollment))
		poll := omniJSON(t, a.request("POST", "/api/omni/devices/enrollments/"+id+"/poll", token, nil), 200)
		require.Equal(t, "expired", poll["status"])
		omniJSON(t, a.request("POST", "/api/omni/devices/enrollments/approve", a.token, map[string]any{"user_code": start["user_code"], "confirm": true}), 409)
		token, start = a.startEnrollment(t)
		id = start["enrollment_id"].(string)
		omniJSON(t, a.request("POST", "/api/omni/devices/enrollments/deny", a.token, map[string]any{"user_code": start["user_code"]}), 200)
		poll = omniJSON(t, a.request("POST", "/api/omni/devices/enrollments/"+id+"/poll", token, nil), 200)
		require.Equal(t, "denied", poll["status"])
		omniJSON(t, a.request("POST", "/api/omni/devices/enrollments/approve", a.token, map[string]any{"user_code": start["user_code"], "confirm": true}), 409)
		enrollment, err = a.app.FindRecordById("mm_device_enrollments", id)
		require.NoError(t, err)
		enrollment.Set("retain_until", time.Now().Add(-time.Second))
		require.NoError(t, a.app.Save(enrollment))
		omniJSON(t, a.request("POST", "/api/omni/devices/enrollments/"+id+"/poll", token, nil), 401)
		a.startEnrollment(t) // triggers terminal metadata cleanup
		_, err = a.app.FindRecordById("mm_device_enrollments", id)
		require.Error(t, err)
	})
	t.Run("limits", func(t *testing.T) {
		a := newOmniTestAPI(t)
		token, start := a.startEnrollment(t)
		for i := 0; i < 4; i++ {
			a.startEnrollment(t)
		}
		limited := a.request("POST", "/api/omni/devices/enrollments", "", map[string]any{"label": "Other laptop", "credential_hash": omniHashTest(omniSecretTest(t))})
		omniJSON(t, limited, 429)
		require.NotEmpty(t, limited.Header().Get("Retry-After"))
		path := "/api/omni/devices/enrollments/" + start["enrollment_id"].(string) + "/poll"
		for i := 0; i < 12; i++ {
			omniJSON(t, a.request("POST", path, token, nil), 200)
		}
		omniJSON(t, a.request("POST", path, token, nil), 429)
		for i := 0; i < 5; i++ {
			omniJSON(t, a.request("POST", "/api/omni/devices/enrollments/inspect", a.token, map[string]any{"user_code": start["user_code"]}), 200)
		}
		limited = a.request("POST", "/api/omni/devices/enrollments/deny", a.token, map[string]any{"user_code": start["user_code"]})
		omniJSON(t, limited, 429)
		require.NotEmpty(t, limited.Header().Get("Retry-After"))
	})
	t.Run("owner admin and expiry", func(t *testing.T) {
		a := newOmniTestAPI(t)
		token, id := a.enroll(t)
		other, err := beszelTests.CreateUserWithRole(a.app, "other-device@example.com", "password123", "user")
		require.NoError(t, err)
		otherToken, err := other.NewAuthToken()
		require.NoError(t, err)
		omniJSON(t, a.request("POST", "/api/omni/devices/"+id+"/revoke", otherToken, nil), 403)
		list := omniJSON(t, a.request("GET", "/api/omni/devices", otherToken, nil), 200)
		require.Empty(t, list["items"])
		list = omniJSON(t, a.request("GET", "/api/omni/devices", a.token, nil), 200)
		require.Len(t, list["items"], 1)
		require.NotContains(t, list["items"].([]any)[0], "credential_hash")
		device, err := a.app.FindRecordById("mm_devices", id)
		require.NoError(t, err)
		device.Set("expires_at", time.Now().Add(-time.Second))
		require.NoError(t, a.app.Save(device))
		omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("ping", map[string]any{})), 401)
		setMember(t, a, other, "owner", true)
		list = omniJSON(t, a.request("GET", "/api/omni/devices", otherToken, nil), 200)
		require.Len(t, list["items"], 1)
		omniJSON(t, a.request("POST", "/api/omni/devices/"+id+"/revoke", otherToken, nil), 200)
		// A revoked/expired bearer hash can never be enrolled as a new active device.
		omniJSON(t, a.request("POST", "/api/omni/devices/enrollments", "", map[string]any{"label": "Reused credential", "credential_hash": omniHashTest(token)}), 409)
	})
}

func TestOmniDeviceTrustedOriginAndTransport(t *testing.T) {
	a := newOmniTestAPI(t)
	req := httptest.NewRequest("GET", "http://spoofed.example/api/omni/devices", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("Authorization", a.token)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	omniJSON(t, rec, 403)
	t.Setenv("MEGAMIND_TRUSTED_PROXY_CIDRS", "192.0.2.0/24")
	rec = httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	omniJSON(t, rec, 200)
}

func TestOmniDeviceLastUsedThrottling(t *testing.T) {
	a := newOmniTestAPI(t)
	token, id := a.enroll(t)
	stored := func() time.Time {
		t.Helper()
		device, err := a.app.FindRecordById("mm_devices", id)
		require.NoError(t, err)
		return device.GetDateTime("last_used_at").Time()
	}
	listed := func() any {
		t.Helper()
		list := omniJSON(t, a.request("GET", "/api/omni/devices", a.token, nil), 200)
		return list["items"].([]any)[0].(map[string]any)["last_used_at"]
	}
	require.True(t, stored().IsZero())
	require.Nil(t, listed())

	omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("ping", map[string]any{})), 200)
	first := stored()
	require.WithinDuration(t, time.Now(), first, 5*time.Second)
	require.Equal(t, first.UTC().Format(time.RFC3339), listed())

	// Within the throttle window nothing is written.
	for _, body := range []any{omniRPCBody("ping", map[string]any{}), omniCall("list_projects", map[string]any{})} {
		a.request("POST", "/api/omni/mcp", token, body)
		require.Equal(t, first, stored())
	}

	// Age the stored value past 60s: the next authenticated POST updates it.
	device, err := a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	aged := time.Now().Add(-61 * time.Second)
	device.Set("last_used_at", aged)
	require.NoError(t, a.app.Save(device))
	omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("ping", map[string]any{})), 200)
	require.True(t, stored().After(aged.Add(30*time.Second)))

	// Unauthenticated and revoked credentials never update presence.
	device, err = a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	device.Set("last_used_at", time.Now().Add(-10*time.Minute))
	require.NoError(t, a.app.Save(device))
	before := stored()
	omniJSON(t, a.request("POST", "/api/omni/mcp", omniSecretTest(t), omniRPCBody("ping", map[string]any{})), 401)
	require.Equal(t, before, stored())
	omniJSON(t, a.request("POST", "/api/omni/devices/"+id+"/revoke", a.token, nil), 200)
	omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("ping", map[string]any{})), 401)
	require.Equal(t, before, stored())
	require.Equal(t, before.UTC().Format(time.RFC3339), listed())
}

// A presence write carries a record loaded before authentication finished; a
// revoke committed meanwhile must not be overwritten by that stale copy.
func TestOmniTouchDeviceKeepsConcurrentRevoke(t *testing.T) {
	a := newOmniTestAPI(t)
	token, id := a.enroll(t)
	stale, err := a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)

	fresh, err := a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	fresh.Set("revoked_at", time.Now())
	require.NoError(t, a.app.Save(fresh))

	megamind.OmniTouchDeviceForTest(a.app, stale)

	after, err := a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	require.False(t, after.GetDateTime("revoked_at").IsZero(), "revoke survives the presence write")
	require.True(t, after.GetDateTime("last_used_at").Time().IsZero(), "revoked devices are never touched")
	// The credential stays rejected by omniDeviceUser.
	omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("ping", map[string]any{})), 401)
}

func TestOmniDevicePollIPLimitAndForwardedIPSpoofing(t *testing.T) {
	a := newOmniTestAPI(t)
	for i := 0; i < 5; i++ {
		a.startEnrollment(t)
	}
	req := httptest.NewRequest("POST", "https://attacker.example/api/omni/devices/enrollments", strings.NewReader(`{}`))
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.30")
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	omniJSON(t, rec, 429)
	// Distinct enrollment IDs cannot evade the per-IP polling limit.
	for i := 0; i < 60; i++ {
		omniJSON(t, a.request("POST", fmt.Sprintf("/api/omni/devices/enrollments/missing%d/poll", i), "invalid", nil), 401)
	}
	rec = a.request("POST", "/api/omni/devices/enrollments/anothermissing/poll", "invalid", nil)
	omniJSON(t, rec, 429)
	require.Equal(t, "60", rec.Header().Get("Retry-After"))
}

func TestOmniDeviceHashReservedAfterOwnerDeletion(t *testing.T) {
	for _, tc := range []struct {
		name    string
		revoked bool
		upgrade bool
	}{
		{"revoked", true, false},
		{"active", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newOmniTestAPI(t)
			secret, start := a.startEnrollment(t)
			approved := omniJSON(t, a.request("POST", "/api/omni/devices/enrollments/approve", a.token, map[string]any{"user_code": start["user_code"], "confirm": true}), 200)
			id := approved["device_id"].(string)
			if tc.revoked {
				omniJSON(t, a.request("POST", "/api/omni/devices/"+id+"/revoke", a.token, nil), 200)
			}
			require.NoError(t, a.app.Delete(a.user))
			device, err := a.app.FindRecordById("mm_devices", id)
			require.NoError(t, err)
			require.Empty(t, device.GetString("owner"))
			require.Equal(t, omniHashTest(secret), device.GetString("credential_hash"))
			omniJSON(t, a.request("POST", "/api/omni/mcp", secret, omniRPCBody("ping", nil)), 401)

			// Expire terminal metadata and trigger the real cleanup in a successful
			// start transaction (a rejected start would roll its cleanup back).
			enrollment, err := a.app.FindRecordById("mm_device_enrollments", start["enrollment_id"].(string))
			require.NoError(t, err)
			enrollment.Set("retain_until", time.Now().Add(-time.Second))
			require.NoError(t, a.app.Save(enrollment))
			_, next := a.startEnrollment(t)
			_, err = a.app.FindRecordById("mm_device_enrollments", enrollment.Id)
			require.Error(t, err)

			other, err := beszelTests.CreateUserWithRole(a.app, "new-owner@example.com", "password123", "user")
			require.NoError(t, err)
			otherToken, err := other.NewAuthToken()
			require.NoError(t, err)
			omniJSON(t, a.request("POST", "/api/omni/devices/enrollments", "", map[string]any{"label": "Reused credential", "credential_hash": omniHashTest(secret)}), 409)

			// Even preexisting pending metadata cannot bypass the unique device
			// hash at approval. Only test DB setup can create this situation.
			pending, err := a.app.FindRecordById("mm_device_enrollments", next["enrollment_id"].(string))
			require.NoError(t, err)
			pending.Set("credential_hash", omniHashTest(secret))
			require.NoError(t, a.app.Save(pending))
			omniJSON(t, a.request("POST", "/api/omni/devices/enrollments/approve", otherToken, map[string]any{"user_code": next["user_code"], "confirm": true}), 503)
			pending, err = a.app.FindRecordById("mm_device_enrollments", pending.Id)
			require.NoError(t, err)
			require.Equal(t, "pending", pending.GetString("status"))
			require.Empty(t, pending.GetString("device"))
			require.Empty(t, pending.GetString("approving_user"))
			devices, err := a.app.FindAllRecords("mm_devices")
			require.NoError(t, err)
			require.Len(t, devices, 1)
			require.Equal(t, id, devices[0].Id)
			require.Empty(t, devices[0].GetString("owner"))
			omniJSON(t, a.request("POST", "/api/omni/mcp", secret, omniRPCBody("ping", nil)), 401)
		})
	}
}

func TestOmniDeviceCredentialRotation(t *testing.T) {
	a := newOmniTestAPI(t)
	old, id := a.enroll(t)
	before, err := a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	stream := omniOpenEventStream(t, a, old, 5*time.Second)
	const path = "/api/omni/devices/rotate"
	omniJSON(t, a.request("POST", path, a.token, nil), 401)

	var wg sync.WaitGroup
	var responses [2]*httptest.ResponseRecorder
	for i := range responses {
		wg.Go(func() { responses[i] = a.request("POST", path, old, nil) })
	}
	wg.Wait()
	// Concurrent calls with the same bearer are one rotation: the second one
	// replays the first instead of issuing another credential.
	require.Equal(t, "no-store", responses[0].Header().Get("Cache-Control"))
	result := omniJSON(t, responses[0], 200)
	credential := result["credential"].(string)
	require.Equal(t, credential, omniJSON(t, responses[1], 200)["credential"])
	decoded, err := base64.RawURLEncoding.DecodeString(credential)
	require.NoError(t, err)
	require.Len(t, decoded, 32)
	require.NotEqual(t, old, credential)
	require.Equal(t, id, result["device_id"])
	require.Equal(t, before.GetDateTime("expires_at").Time().UTC().Format(time.RFC3339), result["expires_at"])
	after, err := a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	require.Equal(t, before.GetDateTime("expires_at"), after.GetDateTime("expires_at"))
	require.Equal(t, before.GetString("owner"), after.GetString("owner"))
	require.Equal(t, omniHashTest(credential), after.GetString("credential_hash"))
	_, err = stream.ReadByte()
	require.ErrorIs(t, err, io.EOF)
	ping := omniRPCBody("ping", map[string]any{})
	omniJSON(t, a.request("POST", "/api/omni/mcp", old, ping), 401)

	// A lost response is recoverable: the old bearer repeats the rotation
	// inside the grace window and gets the same credential, with no write.
	replay := omniJSON(t, a.request("POST", path, old, nil), 200)
	require.Equal(t, credential, replay["credential"])
	require.Equal(t, id, replay["device_id"])
	unchanged, err := a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	require.Equal(t, after.GetDateTime("previous_valid_until"), unchanged.GetDateTime("previous_valid_until"))
	require.Equal(t, after.GetString("rotation_nonce"), unchanged.GetString("rotation_nonce"))
	require.Equal(t, omniHashTest(credential), unchanged.GetString("credential_hash"))
	omniJSON(t, a.request("POST", "/api/omni/mcp", old, ping), 401)

	// Rotation is rate limited per device, replays included (5 calls so far).
	for range 2 {
		omniJSON(t, a.request("POST", path, old, nil), 200)
	}
	limited := a.request("POST", path, credential, nil)
	omniJSON(t, limited, 429)
	require.Equal(t, "60", limited.Header().Get("Retry-After"))
	require.Equal(t, omniHashTest(credential), mustDevice(t, a, id).GetString("credential_hash"))

	// The first authenticated use of the new bearer ends the grace window:
	// the replaced bearer can no longer replay the rotation.
	omniJSON(t, a.request("POST", "/api/omni/mcp", credential, ping), 200)
	retired := mustDevice(t, a, id)
	require.Empty(t, retired.GetString("previous_credential_hash"))
	require.True(t, retired.GetDateTime("previous_valid_until").IsZero())
	require.Empty(t, retired.GetString("rotation_nonce"))
	require.Equal(t, omniHashTest(credential), retired.GetString("credential_hash"))
	omniJSON(t, a.request("POST", path, old, nil), 401)
	omniJSON(t, a.request("POST", "/api/omni/mcp", credential, ping), 200)
}

func TestOmniDeviceRotationRetiresPreviousOnAnyRoute(t *testing.T) {
	a := newOmniTestAPI(t)
	const path = "/api/omni/devices/rotate"
	for _, use := range []struct {
		name, method, route string
		body                any
	}{
		{"mcp", "POST", "/api/omni/mcp", omniRPCBody("ping", map[string]any{})},
		{"me/requests", "GET", "/api/omni/me/requests", nil},
		{"devices/ssh-key", "DELETE", "/api/omni/devices/ssh-key", nil},
	} {
		t.Run(use.name, func(t *testing.T) {
			old, id := a.enroll(t)
			credential := omniJSON(t, a.request("POST", path, old, nil), 200)["credential"].(string)
			// A failed authentication (the old bearer) leaves the window open.
			require.Equal(t, 401, a.request(use.method, use.route, old, use.body).Code)
			require.Equal(t, credential, omniJSON(t, a.request("POST", path, old, nil), 200)["credential"])
			require.Equal(t, 200, a.request(use.method, use.route, credential, use.body).Code)
			require.Empty(t, mustDevice(t, a, id).GetString("previous_credential_hash"))
			omniJSON(t, a.request("POST", path, old, nil), 401)
		})
	}
}

func TestOmniDeviceRotationPublicIPRate(t *testing.T) {
	a := newOmniTestAPI(t)
	token, id := a.enroll(t)
	rotate := func(ip, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "https://mainframe.example/api/omni/devices/rotate", nil)
		req.RemoteAddr = ip + ":1234"
		req.Header.Set("Authorization", "Bearer "+bearer)
		res := httptest.NewRecorder()
		a.mux.ServeHTTP(res, req)
		return res
	}
	// Unknown and malformed bearers count against the IP before any lookup.
	unknown := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	for i := range 30 {
		bearer := unknown
		if i%2 == 1 {
			bearer = "invalid"
		}
		omniJSON(t, rotate("192.0.2.21", bearer), 401)
	}
	limited := rotate("192.0.2.21", token)
	omniJSON(t, limited, 429)
	require.Equal(t, "60", limited.Header().Get("Retry-After"))
	require.Equal(t, omniHashTest(token), mustDevice(t, a, id).GetString("credential_hash"))
	// Another IP is unaffected.
	omniJSON(t, rotate("192.0.2.22", token), 200)
}

func TestOmniDeviceCredentialRotationGrace(t *testing.T) {
	a := newOmniTestAPI(t)
	const path = "/api/omni/devices/rotate"
	first, id := a.enroll(t)
	second := omniJSON(t, a.request("POST", path, first, nil), 200)["credential"].(string)
	// Rotating again with the new bearer issues a fresh credential and moves
	// the grace window: the original bearer is no longer accepted anywhere.
	third := omniJSON(t, a.request("POST", path, second, nil), 200)["credential"].(string)
	require.NotEqual(t, second, third)
	omniJSON(t, a.request("POST", path, first, nil), 401)
	require.Equal(t, third, omniJSON(t, a.request("POST", path, second, nil), 200)["credential"])
	require.Equal(t, omniHashTest(third), mustDevice(t, a, id).GetString("credential_hash"))

	// After the window the replaced bearer is rejected.
	device := mustDevice(t, a, id)
	device.Set("previous_valid_until", time.Now().Add(-time.Second))
	require.NoError(t, a.app.Save(device))
	omniJSON(t, a.request("POST", path, second, nil), 401)

	// A revoked device cannot replay inside the window either.
	fourth := omniJSON(t, a.request("POST", path, third, nil), 200)["credential"].(string)
	omniJSON(t, a.request("POST", "/api/omni/devices/"+id+"/revoke", a.token, nil), 200)
	omniJSON(t, a.request("POST", path, third, nil), 401)
	omniJSON(t, a.request("POST", path, fourth, nil), 401)
}

func mustDevice(t *testing.T, a *omniTestAPI, id string) *core.Record {
	t.Helper()
	device, err := a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	return device
}

func TestOmniDeviceSelfRevokeIsIdempotentAndScoped(t *testing.T) {
	a := newOmniTestAPI(t)
	token, deviceID := a.enroll(t)
	other, otherID := a.enrollLabeled(t, "Other workstation")
	omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("initialize", map[string]any{})), 200)

	// No bearer, a malformed bearer and an unknown bearer are all 401, never
	// a fall-through to /devices/{id}/revoke with id=self.
	omniJSON(t, a.request("POST", "/api/omni/devices/self/revoke", "", nil), 401)
	omniJSON(t, a.request("POST", "/api/omni/devices/self/revoke", "not-a-device-bearer", nil), 401)
	omniJSON(t, a.request("POST", "/api/omni/devices/self/revoke", omniSecretTest(t), nil), 401)
	// A browser login is not a device bearer.
	omniJSON(t, a.request("POST", "/api/omni/devices/self/revoke", a.token, nil), 401)
	require.Equal(t, "active", omniDeviceStatusTest(t, a, deviceID))

	first := a.request("POST", "/api/omni/devices/self/revoke", token, nil)
	require.Equal(t, map[string]any{"revoked": true}, omniJSON(t, first, 200))
	require.Equal(t, "no-store", first.Header().Get("Cache-Control"))
	revokedAt := mustDevice(t, a, deviceID).GetDateTime("revoked_at")
	require.False(t, revokedAt.IsZero())

	// Idempotent: the revoked bearer still matches its hash and gets 200,
	// without moving revoked_at.
	require.Equal(t, map[string]any{"revoked": true}, omniJSON(t, a.request("POST", "/api/omni/devices/self/revoke", token, nil), 200))
	require.Equal(t, revokedAt, mustDevice(t, a, deviceID).GetDateTime("revoked_at"))

	// The revoked bearer is refused everywhere else.
	for _, method := range []string{"initialize", "ping", "tools/list"} {
		omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody(method, map[string]any{})), 401)
	}
	omniJSON(t, a.request("GET", "/api/omni/events", token, nil), 401)
	omniJSON(t, a.request("POST", "/api/omni/devices/rotate", token, nil), 401)

	// The other device of the same owner is untouched.
	require.Equal(t, "active", omniDeviceStatusTest(t, a, otherID))
	omniJSON(t, a.request("POST", "/api/omni/mcp", other, omniRPCBody("initialize", map[string]any{})), 200)
}

func omniDeviceStatusTest(t *testing.T, a *omniTestAPI, id string) string {
	t.Helper()
	if mustDevice(t, a, id).GetDateTime("revoked_at").IsZero() {
		return "active"
	}
	return "revoked"
}

// The page of a person's computers: their sessions under each computer. An
// owner of the company also sees the others' computers, not their sessions.
func TestDevicesPageShowsOwnSessions(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	omniHello(t, a, credential, map[string]any{"session_id": "af2b15d0-7cf2-4dd2-933f-a28413f2df31", "harness": "claude-code", "label": "Fixing the login"})
	_, partner, _ := omniChatPartner(t, a, "partner@example.com", "partner", "Partner laptop")
	page := func(token string) string {
		w := a.request("GET", "/companies/omni/devices", token, nil)
		require.Equal(t, 200, w.Code, w.Body.String())
		return w.Body.String()
	}
	mine := page(a.token)
	require.Contains(t, mine, "Engineering laptop")
	require.Contains(t, mine, "● Fixing the login · Claude Code")
	require.Contains(t, mine, "expira")
	require.NotContains(t, mine, "Partner laptop")
	require.NotContains(t, page(partner), "Fixing the login")

	member, err := a.app.FindFirstRecordByData("mm_members", "account", megamind.AccountForTest(a.app, a.user.Id))
	require.NoError(t, err)
	member.Set("role", "owner")
	require.NoError(t, a.app.Save(member))
	require.Contains(t, page(a.token), "Partner laptop</strong> · partner@example.com")
	omniChatAge(t, a, "af2b15d0-7cf2-4dd2-933f-a28413f2df31", 10*time.Minute)
	require.Contains(t, page(a.token), "○ Fixing the login")
}
