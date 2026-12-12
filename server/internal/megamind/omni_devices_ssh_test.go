//go:build testing

package megamind_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func omniSSHTestKey(t *testing.T) (string, string) {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key, err := ssh.NewPublicKey(public)
	require.NoError(t, err)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " laptop", ssh.FingerprintSHA256(key)
}

func omniSSHTestOwner(t *testing.T, a *omniTestAPI) *core.Record {
	t.Helper()
	a.user.Set("github_login", "Founder")
	a.user.Set("handle", "founder")
	require.NoError(t, a.app.Save(a.user))
	col, err := a.app.FindCollectionByNameOrId("mm_org_access")
	require.NoError(t, err)
	record := core.NewRecord(col)
	record.Set("user", a.user.Id)
	record.Set("github_login", "Founder")
	record.Set("org_role", "owner")
	record.Set("synced_at", time.Now())
	record.Set("owners_synced_at", time.Now())
	require.NoError(t, a.app.Save(record))
	return record
}

func TestOmniDeviceSSHKey(t *testing.T) {
	a := newOmniTestAPI(t)
	token, id := a.enroll(t)
	key, fingerprint := omniSSHTestKey(t)
	path := "/api/omni/devices/ssh-key"
	for _, bearer := range []string{"", "invalid", a.token} {
		omniJSON(t, a.request("PUT", path, bearer, map[string]any{"public_key": key}), 401)
		omniJSON(t, a.request("DELETE", path, bearer, nil), 401)
	}
	result := omniJSON(t, a.request("PUT", path, token, map[string]any{"public_key": key}), 200)
	require.Equal(t, true, result["ok"])
	require.Equal(t, fingerprint, result["fingerprint"])
	device, err := a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	require.Equal(t, key, device.GetString("ssh_public_key"))
	updates := 0
	a.app.OnRecordUpdate("mm_devices").BindFunc(func(e *core.RecordEvent) error {
		if e.Record.Id == id {
			updates++
		}
		return e.Next()
	})
	result = omniJSON(t, a.request("PUT", path, token, map[string]any{"public_key": strings.TrimSuffix(key, " laptop") + " desktop"}), 200)
	require.Equal(t, map[string]any{"ok": true, "fingerprint": fingerprint}, result)
	require.Zero(t, updates)
	for _, invalid := range []string{"", "ssh-ed25519 AAAA", "ssh-rsa not-base64", key + "\n", key + "\r", key + "\n" + key, key + strings.Repeat("x", 1024), "no-pty " + key, strings.Replace(key, "ssh-ed25519", "ssh-rsa", 1)} {
		omniJSON(t, a.request("PUT", path, token, map[string]any{"public_key": invalid}), 400)
	}
	device, err = a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	require.Equal(t, key, device.GetString("ssh_public_key"))
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	rsaKey, err := ssh.NewPublicKey(&private.PublicKey)
	require.NoError(t, err)
	replacement := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(rsaKey)))
	other, _ := omniSSHTestKey(t)
	result = omniJSON(t, a.request("PUT", path, token, map[string]any{"public_key": other}), 409)
	require.Equal(t, fingerprint, result["fingerprint"])
	e := result["error"].(map[string]any)
	require.Equal(t, "ssh_key_exists", e["code"])
	require.NotEmpty(t, e["message"])
	require.Equal(t, map[string]any{"fingerprint": fingerprint}, e["detail"])
	require.Zero(t, updates)
	device, err = a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	require.Equal(t, key, device.GetString("ssh_public_key"))
	result = omniJSON(t, a.request("PUT", path, token, map[string]any{"public_key": replacement, "rotate": true}), 200)
	require.Equal(t, map[string]any{"ok": true, "fingerprint": ssh.FingerprintSHA256(rsaKey)}, result)
	device, err = a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	require.Equal(t, replacement, device.GetString("ssh_public_key"))
	omniJSON(t, a.request("DELETE", path, token, nil), 200)
	device, err = a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	require.Empty(t, device.GetString("ssh_public_key"))
	omniJSON(t, a.request("DELETE", path, token, nil), 200)
	device.Set("revoked_at", time.Now())
	require.NoError(t, a.app.Save(device))
	omniJSON(t, a.request("PUT", path, token, map[string]any{"public_key": key}), 401)
	omniJSON(t, a.request("DELETE", path, token, nil), 401)
}

func TestOmniDeviceSSHKeyReadonly(t *testing.T) {
	a := newOmniTestAPI(t)
	token, id := a.enroll(t)
	key, _ := omniSSHTestKey(t)
	path := "/api/omni/devices/ssh-key"
	omniJSON(t, a.request("PUT", path, token, map[string]any{"public_key": key}), 200)
	a.user.Set("role", "readonly")
	require.NoError(t, a.app.Save(a.user))
	other, _ := omniSSHTestKey(t)
	omniJSON(t, a.request("PUT", path, token, map[string]any{"public_key": other}), 403)
	omniJSON(t, a.request("DELETE", path, token, nil), 403)
	device, err := a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	require.Equal(t, key, device.GetString("ssh_public_key"))
}

func TestOmniDeviceSSHKeyRateLimit(t *testing.T) {
	a := newOmniTestAPI(t)
	token, id := a.enroll(t)
	write := func(method, ip, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://mainframe.example/api/omni/devices/ssh-key", nil)
		req.RemoteAddr = ip + ":1234"
		req.Header.Set("Authorization", "Bearer "+bearer)
		res := httptest.NewRecorder()
		a.mux.ServeHTTP(res, req)
		return res
	}
	omniJSON(t, write("DELETE", "192.0.2.12", "invalid"), 401)
	public, authenticated := megamind.OmniSSHKeyRateWindowForTest("ssh-key-ip:192.0.2.12")
	require.True(t, public)
	require.False(t, authenticated)
	for range 20 {
		omniJSON(t, write("DELETE", "192.0.2.11", token), 200)
	}
	public, authenticated = megamind.OmniSSHKeyRateWindowForTest("ssh-key-device:" + id)
	require.False(t, public)
	require.True(t, authenticated)
	res := write("PUT", "192.0.2.11", token)
	omniJSON(t, res, 429)
	require.Equal(t, "60", res.Header().Get("Retry-After"))
}

func TestOmniOwnersSSHKeysSnapshotFreshness(t *testing.T) {
	a := newOmniTestAPI(t)
	t.Setenv("MEGAMIND_OWNERS_SYNC_TOKEN", "vm-secret")
	access := omniSSHTestOwner(t, a)
	for _, tc := range []struct {
		name, ttl, syncError string
		syncedAt             any
		status               int
	}{
		{"fresh", "", "", time.Now().Add(-time.Hour), 200},
		{"old", "", "", time.Now().Add(-3 * time.Hour), 503},
		{"missing", "", "", "", 503},
		{"future", "", "", time.Now().Add(time.Hour), 503},
		{"owners sync error", "", "GitHub unavailable", time.Now(), 503},
		{"custom TTL", "30m", "", time.Now().Add(-time.Hour), 503},
		{"invalid TTL", "0s", "", time.Now(), 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MEGAMIND_OWNERS_SYNC_SNAPSHOT_TTL", tc.ttl)
			access.Set("owners_synced_at", tc.syncedAt)
			access.Set("owners_error", tc.syncError)
			require.NoError(t, a.app.Save(access))
			body := omniJSON(t, a.request("GET", "/api/omni/owners/ssh-keys", "vm-secret", nil), tc.status)
			if tc.status == 503 {
				require.NotContains(t, body, "owners")
			}
		})
	}
}

func TestOmniOwnersSSHKeysIgnoreCollaboratorFailure(t *testing.T) {
	a := newOmniTestAPI(t)
	t.Setenv("MEGAMIND_OWNERS_SYNC_TOKEN", "vm-secret")
	t.Setenv("MEGAMIND_GITHUB_ORG", "omni-ogtech")
	t.Setenv("MEGAMIND_GITHUB_TOKEN", "fake-token")
	a.user.Set("github_login", "Founder")
	require.NoError(t, a.app.Save(a.user))
	col, err := a.app.FindCollectionByNameOrId("mm_projects")
	require.NoError(t, err)
	project := core.NewRecord(col)
	project.Set("key", "gone")
	project.Set("title", "Gone")
	project.Set("status", "active")
	project.Set("synced_at", time.Now())
	project.Set("repos", []string{"github.com/omni-ogtech/deleted"})
	require.NoError(t, a.app.Save(project))
	var adminsDown atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/orgs/omni-ogtech/members" && r.URL.Query().Get("role") == "admin":
			if adminsDown.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			fmt.Fprint(w, `[{"login":"founder"}]`)
		case r.URL.Path == "/orgs/omni-ogtech/members":
			fmt.Fprint(w, `[{"login":"founder"}]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	defer megamind.OmniSetGitHubAPIForTest(server.URL)()
	megamind.OmniRunOrgSyncForTest(a.app)
	access, err := a.app.FindFirstRecordByFilter("mm_org_access", "user = {:u}", dbx.Params{"u": a.user.Id})
	require.NoError(t, err)
	require.Equal(t, "owner", access.GetString("org_role"))
	require.Contains(t, access.GetString("error"), "404")
	require.Empty(t, access.GetString("owners_error"))
	body := omniJSON(t, a.request("GET", "/api/omni/owners/ssh-keys", "vm-secret", nil), 200)
	require.Len(t, body["owners"], 1)

	adminsDown.Store(true)
	megamind.OmniRunOrgSyncForTest(a.app)
	access, err = a.app.FindFirstRecordByFilter("mm_org_access", "user = {:u}", dbx.Params{"u": a.user.Id})
	require.NoError(t, err)
	require.Contains(t, access.GetString("owners_error"), "502")
	omniJSON(t, a.request("GET", "/api/omni/owners/ssh-keys", "vm-secret", nil), 503)
}

func TestOmniOwnersSSHKeys(t *testing.T) {
	a := newOmniTestAPI(t)
	t.Setenv("MEGAMIND_OWNERS_SYNC_TOKEN", "vm-secret")
	t.Setenv("MEGAMIND_SSH_HOST", "ssh.example")
	t.Setenv("MEGAMIND_GITHUB_ORG", "example-org")
	access := omniSSHTestOwner(t, a)
	token, id := a.enroll(t)
	key, fingerprint := omniSSHTestKey(t)
	omniJSON(t, a.request("PUT", "/api/omni/devices/ssh-key", token, map[string]any{"public_key": key}), 200)
	_, _, otherToken := omniChatPartner(t, a, "nonowner@example.com", "nonowner", "Other laptop")
	otherKey, _ := omniSSHTestKey(t)
	omniJSON(t, a.request("PUT", "/api/omni/devices/ssh-key", otherToken, map[string]any{"public_key": otherKey}), 200)
	path := "/api/omni/owners/ssh-keys"
	for _, bearer := range []string{"", "wrong", token, a.token} {
		omniJSON(t, a.request("GET", path, bearer, nil), 401)
	}
	read := func() map[string]any {
		return omniJSON(t, a.request("GET", path, "vm-secret", nil), 200)
	}
	response := read()
	require.Equal(t, "example-org", response["org"])
	require.Equal(t, map[string]any{"ssh_host": "ssh.example"}, response["hosts"])
	owners := response["owners"].([]any)
	require.Len(t, owners, 1)
	owner := owners[0].(map[string]any)
	require.Equal(t, "Founder", owner["login"])
	require.Equal(t, "founder", owner["user"])
	require.Equal(t, "founder", owner["handle"])
	keys := owner["keys"].([]any)
	require.Equal(t, []any{map[string]any{"public_key": key, "fingerprint": fingerprint, "device_id": id, "device_label": "Engineering laptop"}}, keys)
	for _, field := range []string{"revoked_at", "expires_at"} {
		device, err := a.app.FindRecordById("mm_devices", id)
		require.NoError(t, err)
		device.Set(field, time.Now().Add(-time.Hour))
		require.NoError(t, a.app.Save(device))
		owners = read()["owners"].([]any)
		require.Len(t, owners, 1)
		require.Empty(t, owners[0].(map[string]any)["keys"])
		omniJSON(t, a.request("GET", "/api/omni/devices/ssh-profile", token, nil), 401)
		omniJSON(t, a.request("PUT", "/api/omni/devices/ssh-key", token, map[string]any{"public_key": key}), 401)
		if field == "revoked_at" {
			device.Set("revoked_at", "")
			device.Set("expires_at", time.Now().Add(time.Hour))
			require.NoError(t, a.app.Save(device))
		}
	}
	access.Set("org_role", "member")
	require.NoError(t, a.app.Save(access))
	require.Empty(t, read()["owners"])
	access.Set("org_role", "owner")
	require.NoError(t, a.app.Save(access))
	a.user.Set("github_login", "Changed")
	require.NoError(t, a.app.Save(a.user))
	require.Empty(t, read()["owners"])
	a.user.Set("github_login", "")
	require.NoError(t, a.app.Save(a.user))
	require.Empty(t, read()["owners"])
	t.Setenv("OMNI_OWNERS_SYNC_TOKEN", "tenant-secret")
	omniJSON(t, a.request("GET", path, "tenant-secret", nil), 401)
	t.Setenv("MEGAMIND_OWNERS_SYNC_TOKEN", "")
	omniJSON(t, a.request("GET", path, "vm-secret", nil), 404)
	omniJSON(t, a.request("GET", path, "", nil), 404)
	require.NoError(t, os.Unsetenv("MEGAMIND_OWNERS_SYNC_TOKEN"))
	omniJSON(t, a.request("GET", path, "tenant-secret", nil), 200)
	t.Setenv("OMNI_OWNERS_SYNC_TOKEN", "")
	require.NoError(t, os.Unsetenv("OMNI_OWNERS_SYNC_TOKEN"))
	omniJSON(t, a.request("GET", path, "", nil), 404)
}

func TestOmniDeviceSSHProfile(t *testing.T) {
	a := newOmniTestAPI(t)
	t.Setenv("MEGAMIND_SSH_HOST", "ssh.example")
	t.Setenv("MEGAMIND_GITHUB_ORG", "example-org")
	token, _ := a.enroll(t)
	path := "/api/omni/devices/ssh-profile"
	for _, bearer := range []string{"", a.token} {
		omniJSON(t, a.request("GET", path, bearer, nil), 401)
	}
	profile := omniJSON(t, a.request("GET", path, token, nil), 200)
	require.Equal(t, map[string]any{
		"org": "example-org", "ssh_host": "ssh.example", "user": "", "org_role": "unknown",
		"ssh_key_put": "non_destructive",
	}, profile)
	access := omniSSHTestOwner(t, a)
	profile = omniJSON(t, a.request("GET", path, token, nil), 200)
	require.Equal(t, "founder", profile["user"])
	require.Equal(t, "owner", profile["org_role"])
	require.Equal(t, "non_destructive", profile["ssh_key_put"])
	access.Set("org_role", "member")
	require.NoError(t, a.app.Save(access))
	profile = omniJSON(t, a.request("GET", path, token, nil), 200)
	require.Equal(t, "member", profile["org_role"])
}

func TestMegamindSSHHost(t *testing.T) {
	t.Setenv("MEGAMIND_SSH_HOST", "")
	for _, tenant := range []string{"arca", "omni", "lumen"} {
		t.Setenv("MEGAMIND_TENANT", tenant)
		t.Setenv(strings.ToUpper(tenant)+"_SSH_HOST", "tenant.example")
		require.Empty(t, megamind.SSHHost())
		t.Setenv("MEGAMIND_SSH_HOST", "override.example")
		require.Equal(t, "override.example", megamind.SSHHost())
		t.Setenv("MEGAMIND_SSH_HOST", "")
		require.NoError(t, os.Unsetenv("MEGAMIND_SSH_HOST"))
		require.Equal(t, "tenant.example", megamind.SSHHost())
		t.Setenv("MEGAMIND_SSH_HOST", "")
	}
}
