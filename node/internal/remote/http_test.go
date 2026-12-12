package remote

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStatusErrorFeatureFlag(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "https://hub.example/api/omni/me/device-prefs", nil)
	for _, tc := range []struct{ name, body, flag string }{
		{"legacy string", `{"error":"feature_disabled","flag":"MEGAMIND_DEVICE_PREFS"}`, "MEGAMIND_DEVICE_PREFS"},
		{"legacy flag with object", `{"error":{"code":"feature_disabled"},"flag":"MEGAMIND_DEVICE_PREFS"}`, "MEGAMIND_DEVICE_PREFS"},
		{"nested flag", `{"error":{"code":"feature_disabled","message":"Off","detail":{"flag":"MEGAMIND_DEVICE_PREFS"}}}`, "MEGAMIND_DEVICE_PREFS"},
		{"unsafe flag", `{"error":{"code":"feature_disabled","detail":{"flag":"not safe"}}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := statusError(req, http.StatusNotImplemented, []byte(tc.body))
			if got.Code != "feature_disabled" || got.Flag != tc.flag {
				t.Fatalf("got code %q, flag %q; want feature_disabled, %q", got.Code, got.Flag, tc.flag)
			}
		})
	}
}
