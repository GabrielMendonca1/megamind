package megamind_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDirectoryDevicePrefs(t *testing.T) {
	t.Setenv("MEGAMIND_DEVICE_PREFS", "0")
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "0")
	a := newOmniTestAPI(t)
	device, _ := a.enroll(t)
	other, _ := a.enroll(t)
	path := "/api/omni/me/device-prefs"
	// A disabled feature names itself instead of answering a bare 404.
	disabled := omniJSON(t, a.request("GET", path, device, nil), 501)
	require.Equal(t, "MEGAMIND_DEVICE_PREFS", disabled["flag"])
	e := disabled["error"].(map[string]any)
	require.Equal(t, "feature_disabled", e["code"])
	require.Equal(t, map[string]any{"feature": "device_prefs", "flag": "MEGAMIND_DEVICE_PREFS"}, e["detail"])
	// Account login needs prefs (mm syncs them right after login): it implies the flag.
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "1")
	require.Equal(t, 200, a.request("GET", path, device, nil).Code)
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "0")
	t.Setenv("MEGAMIND_DEVICE_PREFS", "1")
	require.Equal(t, 401, a.request("GET", path, a.token, nil).Code)
	defaults := map[string]any{"auto_open": "projects", "home_set": false, "os": ""}
	require.Equal(t, defaults, omniJSON(t, a.request("GET", path, device, nil), 200))
	prefs := map[string]any{"auto_open": "off", "home_set": true, "os": "win32"}
	require.Equal(t, prefs, omniJSON(t, a.request("PUT", path, device, prefs), 200))
	require.Equal(t, prefs, omniJSON(t, a.request("GET", path, device, nil), 200))
	require.Equal(t, defaults, omniJSON(t, a.request("GET", path, other, nil), 200))
	require.Equal(t, 400, a.request("PUT", path, device, map[string]any{"auto_open": "all", "os": "linux"}).Code)
}

func TestDirectoryPrefsRelabelsExistingDevice(t *testing.T) {
	t.Setenv("MEGAMIND_DEVICE_PREFS", "1")
	a := newOmniTestAPI(t)
	device, id := a.enrollLabeled(t, "192.168.1.10 Megamind")
	_, other := a.enrollLabeled(t, "Other laptop")
	path := "/api/omni/me/device-prefs"
	omniJSON(t, a.request("PUT", path, device, map[string]any{"auto_open": "off", "home_set": true, "os": "linux", "label": "Office PC Megamind"}), 200)
	labels := map[string]any{}
	for _, raw := range omniJSON(t, a.request("GET", "/api/omni/devices", a.token, nil), 200)["items"].([]any) {
		item := raw.(map[string]any)
		labels[item["id"].(string)] = item["label"]
	}
	require.Equal(t, "Office PC Megamind", labels[id])
	require.Equal(t, "Other laptop", labels[other])
}

// Account login is advertised only with the companion features mm needs to sync.
func TestDirectoryAccountLoginImpliesCompanionFeatures(t *testing.T) {
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "1")
	t.Setenv("MEGAMIND_DEVICE_PREFS", "")
	t.Setenv("MEGAMIND_INBOX_OPEN_V2", "")
	a := newOmniTestAPI(t)
	features := omniJSON(t, a.request("GET", "/api/health", "", nil), 200)["directory"].(map[string]any)["features"]
	require.Subset(t, features, []any{"account_login", "device_prefs", "inbox_open_v2"})
}
