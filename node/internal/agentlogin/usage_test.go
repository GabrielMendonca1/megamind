package agentlogin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type stubTransport func(*http.Request) (*http.Response, error)

func (f stubTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestUsageRedaction(t *testing.T) {
	for _, id := range []string{"anthropic", "openai-codex"} {
		client := &http.Client{Transport: stubTransport(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") != "Bearer secret" || r.URL.Scheme != "https" {
				t.Fatal("invalid request")
			}
			data := `{"five_hour":{"utilization":12},"seven_day":{"utilization":90},"profile":"secret"}`
			if id == "openai-codex" {
				data = `{"rate_limit":{"primary_window":{"used_percent":12},"secondary_window":{"limit_window_seconds":604800,"used_percent":90}},"profile":"secret"}`
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
		})}
		var a Account
		readLimits(context.Background(), client, id, loginSlot{Access: "secret", AccountID: "secret"}, &a)
		if a.Session == nil || a.Weekly == nil || a.Session.Used != 12 || a.Weekly.Used != 90 {
			t.Fatalf("bad windows for %s", id)
		}
		raw, _ := json.Marshal(a)
		if strings.Contains(string(raw), "secret") {
			t.Fatal("unexpected account field")
		}
	}
}
func TestUsageUnsaved(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	put(t, dir, "auth.json", `{"anthropic":{"access":"different"}}`)
	put(t, dir, "accounts.json", `{"accounts":{"anthropic":{"demo":{"access":"mock"}}},"active":{"anthropic":"demo"}}`)
	profile, err := loadProfile(dir)
	if err != nil || !profile.drift("anthropic") || profile.unsaved("anthropic") {
		t.Fatal("login drift not detected")
	}
	for _, name := range []string{"demo", "bad name", "missing"} {
		if Switch(context.Background(), "anthropic", name) == nil {
			t.Fatalf("unexpected switch to %q", name)
		}
	}
}

func TestUsageUnnamedKey(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	put(t, dir, "auth.json", `{"anthropic":{"type":"api_key","key":"test-only"}}`)
	providers, err := Usage(context.Background())
	if err != nil || !providers[0].Unsaved || providers[0].Drift || len(providers[0].Accounts) != 1 {
		t.Fatal("missing unnamed login")
	}
}

func TestProvidersReadOnlyLabels(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	put(t, dir, "auth.json", `{"custom":{"type":"api_key","key":"secret"},"anthropic":{"type":"oauth","access":"unsaved"},"another":{"access":"changed"}}`)
	put(t, dir, "accounts.json", `{"active":{"custom":"work","another":"old"},"accounts":{"custom":{"work":{"type":"api_key","key":"secret"},"home":{"access":"private"}},"another":{"old":{"access":"previous"}}}}`)
	providers, err := Providers()
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(providers)
	want := `[{"id":"another","accounts":[{"name":"old","default":false}]},{"id":"anthropic","accounts":[{"name":"","default":false}]},{"id":"custom","accounts":[{"name":"home","default":false},{"name":"work","default":true}]}]`
	if string(got) != want {
		t.Fatalf("wrong labels or extra fields: %s", got)
	}
	put(t, dir, "auth.json", `{`)
	if data, err := Providers(); err == nil || data != nil {
		t.Fatal("invalid profile")
	}
}
