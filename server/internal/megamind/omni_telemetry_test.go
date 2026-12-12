//go:build testing

package megamind_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func telemetryBody(events ...map[string]any) map[string]any {
	return map[string]any{
		"common": map[string]any{"app_version": "1.2.3", "platform": "darwin", "arch": "arm64", "os_version": "15.1", "channel": "stable", "install_id": "i-1", "session_id": "s-1"},
		"events": events,
	}
}
func telemetryEvent(name string, props map[string]any) map[string]any {
	return map[string]any{"name": name, "ts": "2026-01-02T03:04:05Z", "props": props}
}

func TestOmniTelemetry(t *testing.T) {
	api := newOmniTestAPI(t)
	token, deviceID := api.enroll(t)

	t.Run("unauthorized", func(t *testing.T) {
		for _, bad := range []string{"", "nope", omniSecretTest(t), api.token} {
			res := omniJSON(t, api.request("POST", "/api/omni/telemetry", bad, telemetryBody(telemetryEvent("app_opened", nil))), 401)
			require.Equal(t, "unauthorized", res["error"])
		}
	})
	t.Run("invalid", func(t *testing.T) {
		for _, body := range []any{"not json", `{"events":[]}`, `{"common":{},"events":"x"}`, telemetryBody(), telemetryBody(make([]map[string]any, 51)...)} {
			res := omniJSON(t, api.request("POST", "/api/omni/telemetry", token, body), 400)
			require.Equal(t, "invalid", res["error"])
		}
		events := make([]map[string]any, 51)
		for i := range events {
			events[i] = telemetryEvent("app_opened", nil)
		}
		omniJSON(t, api.request("POST", "/api/omni/telemetry", token, telemetryBody(events...)), 400)
	})
	t.Run("too large", func(t *testing.T) {
		big := telemetryBody(telemetryEvent("app_opened", map[string]any{"k": strings.Repeat("x", 70<<10)}))
		omniJSON(t, api.request("POST", "/api/omni/telemetry", token, big), 413)
	})
	t.Run("allowlist and props", func(t *testing.T) {
		props := map[string]any{"s": strings.Repeat("é", 300), "n": 3.5, "b": true, "z": nil, "obj": map[string]any{"a": 1}, "arr": []any{1}}
		for i := 0; i < 25; i++ {
			props[fmt.Sprintf("x%02d", i)] = i
		}
		res := omniJSON(t, api.request("POST", "/api/omni/telemetry", token, telemetryBody(
			telemetryEvent("app_opened", props),
			telemetryEvent("secret_event", nil),
			map[string]any{"name": "agent_started", "ts": "yesterday"},
		)), 202)
		require.Equal(t, float64(1), res["accepted"])
		require.Equal(t, float64(2), res["dropped"])

		records, err := api.app.FindAllRecords("mm_app_telemetry_events")
		require.NoError(t, err)
		require.Len(t, records, 1)
		r := records[0]
		require.Equal(t, deviceID, r.GetString("device"))
		require.Equal(t, api.user.Id, r.GetString("user"))
		require.Equal(t, "app_opened", r.GetString("name"))
		require.Equal(t, "1.2.3", r.GetString("app_version"))
		require.Equal(t, "s-1", r.GetString("session_id"))
		require.Equal(t, "2026-01-02T03:04:05Z", r.GetDateTime("ts").Time().Format("2006-01-02T15:04:05Z07:00"))
		var stored map[string]any
		require.NoError(t, r.UnmarshalJSONField("props", &stored))
		require.Len(t, stored, 20)
		require.NotContains(t, stored, "obj")
		require.NotContains(t, stored, "arr")
		require.Equal(t, 200, len([]rune(stored["s"].(string))))
	})
	t.Run("agent install state", func(t *testing.T) {
		props := map[string]any{"distribution": "mark", "state": "error", "operation": "migrate", "failure_category": "migration-failed", "failures": float64(3)}
		res := omniJSON(t, api.request("POST", "/api/omni/telemetry", token, telemetryBody(telemetryEvent("agent_install_state", props))), 202)
		require.Equal(t, float64(1), res["accepted"])
		r, err := api.app.FindFirstRecordByFilter("mm_app_telemetry_events", "name = 'agent_install_state'")
		require.NoError(t, err)
		var stored map[string]any
		require.NoError(t, r.UnmarshalJSONField("props", &stored))
		require.Equal(t, props, stored)
	})
	t.Run("collection is superuser only", func(t *testing.T) {
		c, err := api.app.FindCollectionByNameOrId("mm_app_telemetry_events")
		require.NoError(t, err)
		require.Nil(t, c.ListRule)
		require.Nil(t, c.ViewRule)
		require.Nil(t, c.CreateRule)
	})
	t.Run("rate limit", func(t *testing.T) {
		other, _ := api.enrollLabeled(t, "Second laptop")
		var last int
		for i := 0; i < 121; i++ {
			last = api.request("POST", "/api/omni/telemetry", other, telemetryBody(telemetryEvent("app_opened", nil))).Code
			if i < 120 {
				require.Equal(t, 202, last)
			}
		}
		require.Equal(t, 429, last)
		omniJSON(t, api.request("POST", "/api/omni/telemetry", token, telemetryBody(telemetryEvent("app_opened", nil))), 202)
	})
	t.Run("large props with escapes still stored", func(t *testing.T) {
		before, err := api.app.CountRecords("mm_app_telemetry_events")
		require.NoError(t, err)
		props := map[string]any{}
		for i := 0; i < 20; i++ {
			props[fmt.Sprintf("%03d%s", i, strings.Repeat("<", 197))] = strings.Repeat("&>", 100)
		}
		res := omniJSON(t, api.request("POST", "/api/omni/telemetry", token, telemetryBody(telemetryEvent("app_opened", props))), 202)
		require.Equal(t, float64(1), res["accepted"])
		after, err := api.app.CountRecords("mm_app_telemetry_events")
		require.NoError(t, err)
		require.Equal(t, before+1, after)
	})
	t.Run("zero ts dropped", func(t *testing.T) {
		res := omniJSON(t, api.request("POST", "/api/omni/telemetry", token, telemetryBody(
			map[string]any{"name": "app_opened", "ts": "0001-01-01T00:00:00Z"})), 202)
		require.Equal(t, float64(1), res["dropped"])
	})
	t.Run("event_id idempotent", func(t *testing.T) {
		ev := telemetryEvent("app_opened", nil)
		ev["event_id"] = "evt-1"
		for i := 0; i < 2; i++ {
			res := omniJSON(t, api.request("POST", "/api/omni/telemetry", token, telemetryBody(ev, ev)), 202)
			require.Equal(t, float64(2), res["accepted"])
			require.Equal(t, float64(0), res["dropped"])
		}
		records, err := api.app.FindAllRecords("mm_app_telemetry_events", dbx.HashExp{"event_id": "evt-1"})
		require.NoError(t, err)
		require.Len(t, records, 1)
		ev["event_id"] = strings.Repeat("a", 65)
		res := omniJSON(t, api.request("POST", "/api/omni/telemetry", token, telemetryBody(ev)), 202)
		require.Equal(t, float64(1), res["dropped"])
	})
	t.Run("storage failure rolls back and returns 503", func(t *testing.T) {
		before, err := api.app.CountRecords("mm_app_telemetry_events")
		require.NoError(t, err)
		calls := 0
		hook := api.app.OnRecordCreateExecute("mm_app_telemetry_events").BindFunc(func(e *core.RecordEvent) error {
			calls++
			if calls == 2 {
				return errors.New("disk gone")
			}
			return e.Next()
		})
		defer api.app.OnRecordCreateExecute("mm_app_telemetry_events").Unbind(hook)
		res := omniJSON(t, api.request("POST", "/api/omni/telemetry", token, telemetryBody(
			telemetryEvent("app_opened", nil), telemetryEvent("agent_started", nil))), 503)
		require.Equal(t, "unavailable", res["error"])
		after, err := api.app.CountRecords("mm_app_telemetry_events")
		require.NoError(t, err)
		require.Equal(t, before, after)
	})
}
