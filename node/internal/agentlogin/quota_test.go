package agentlogin

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestQuotaWindows(t *testing.T) {
	const weekly = `{"used_percent":17,"limit_window_seconds":604800,"reset_at":4102444800}`
	for _, tc := range []struct{ id, body, state, reason string }{
		{claude, `{"five_hour":{"utilization":0,"resets_at":"2100-01-01T00:00:00Z"},"seven_day":{"utilization":88,"resets_at":"2100-01-01T00:00:00Z"}}`, "available", ""},
		{claude, `{"five_hour":{},"seven_day":{"utilization":7,"resets_at":"2100-01-01T00:00:00Z"}}`, "unknown", "missing_window"},
		{claude, `{"five_hour":{"utilization":100}}`, "limited", "window_full"},
		{claude, `{"five_hour":{"utilization":7,"resets_at":"2000-01-01T00:00:00Z"},"seven_day":{"utilization":0}}`, "unknown", "unverified_reset"},
		{claude, `{}`, "unknown", "unavailable"},
		{"openai-codex", `{"rate_limit":{"allowed":true,"primary_window":` + weekly + `}}`, "available", ""},
		{"openai-codex", `{"rate_limit":{"primary_window":` + weekly + `}}`, "unknown", "missing_window"},
		{"openai-codex", `{"rate_limit":{"allowed":false,"primary_window":` + weekly + `}}`, "limited", "provider_limit"},
		{"openai-codex", `{"rate_limit":{"limit_reached":true}}`, "limited", "provider_limit"},
		{"openai-codex", `{"rate_limit":{"primary_window":{"used_percent":50,"reset_at":4102444800},"secondary_window":` + weekly + `}}`, "available", ""},
	} {
		t.Run(tc.id+"/"+tc.reason, func(t *testing.T) {
			p := usageProfile{Slots: map[string]loginSlot{tc.id: {Type: "oauth", Access: "fake"}}}
			client := &http.Client{Transport: stubTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			rows, err := p.quotas(t.Context(), client, tc.id)
			if err != nil || len(rows) != 1 || !rows[0].Active || rows[0].State != tc.state || rows[0].Reason != tc.reason {
				t.Fatalf("unexpected: %+v %v", rows, err)
			}
		})
	}
}

func TestQuotaNoFallbackOrKeyDisclosure(t *testing.T) {
	p := usageProfile{Active: map[string]string{claude: "personal"}, Accounts: map[string]map[string]loginSlot{claude: {"personal": {Access: "secret-one"}, "backup": {Access: "secret-two"}}, "google": {"billable": {Type: "api_key", Key: "secret-key"}}}, Slots: map[string]loginSlot{claude: {Access: "secret-one"}, "other": {Type: "api_key", Key: "secret-unnamed"}}}
	var calls atomic.Int32
	client := &http.Client{Transport: stubTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.URL.Host != "api.anthropic.com" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer secret-") {
			t.Error("unexpected provider")
		}
		return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader("secret"))}, nil
	})}
	rows, err := p.quotas(t.Context(), client, claude)
	if err != nil || calls.Load() != 1 || len(rows) != 1 || rows[0].Name != "personal" || rows[0].Reason != "expired" {
		t.Fatalf("unexpected fallback: %+v %v", rows, err)
	}
	rows, err = p.quotas(t.Context(), client, "")
	raw, _ := json.Marshal(rows)
	if err != nil || calls.Load() != 3 || len(rows) != 4 || rows[2].Active || !rows[3].Active || rows[2].Kind != "api_key" || strings.Contains(string(raw), "secret") {
		t.Fatal("wrong inventory or credential leak")
	}
	p.Slots[claude] = loginSlot{Access: "different"}
	rows, err = p.quotas(t.Context(), client, claude)
	if err != nil || calls.Load() != 3 || len(rows) != 1 || rows[0].Reason != "login_changed" {
		t.Fatal("used a different account")
	}
}
