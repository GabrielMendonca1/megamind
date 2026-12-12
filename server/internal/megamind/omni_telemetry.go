package megamind

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

const (
	omniTelemetryBodyLimit  = 64 << 10
	omniTelemetryMaxEvents  = 50
	omniTelemetryMaxProps   = 20
	omniTelemetryMaxString  = 200
	omniTelemetryMaxID      = 64
	omniTelemetryMaxProp    = 64 << 10
	omniTelemetryRateLimit  = 120
	omniTelemetryRetention  = 180 * 24 * time.Hour
	omniTelemetryCollection = "mm_app_telemetry_events"
)

var omniTelemetryNames = map[string]bool{
	"app_opened": true, "agent_started": true, "agent_prompt_sent": true, "agent_error": true,
	"agent_hook_install_failed": true, "daemon_start_failed": true, "main_thread_hang_detected": true,
	"runtime_rpc_start_failed": true, "workspace_created": true, "workspace_create_failed": true, "repo_added": true,
	// Per-machine Agent/Mark install state reported by the desktop updater.
	"agent_install_state": true,
}

type omniTelemetryCommon struct {
	AppVersion string `json:"app_version"`
	Platform   string `json:"platform"`
	Arch       string `json:"arch"`
	OSVersion  string `json:"os_version"`
	Channel    string `json:"channel"`
	InstallID  string `json:"install_id"`
	SessionID  string `json:"session_id"`
}
type omniTelemetryEvent struct {
	Name    string         `json:"name"`
	EventID string         `json:"event_id"`
	TS      string         `json:"ts"`
	Props   map[string]any `json:"props"`
}
type omniTelemetryBody struct {
	Common omniTelemetryCommon  `json:"common"`
	Events []omniTelemetryEvent `json:"events"`
}

type omniTelemetry struct {
	mu      sync.Mutex
	windows map[string]omniRateWindow
}

func newOmniTelemetry() *omniTelemetry { return &omniTelemetry{windows: map[string]omniRateWindow{}} }

func (t *omniTelemetry) allow(device string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	for key, w := range t.windows {
		if now.Sub(w.start) >= time.Hour {
			delete(t.windows, key)
		}
	}
	w := t.windows[device]
	if w.count >= omniTelemetryRateLimit {
		return false
	}
	if w.count == 0 {
		w.start = now
	}
	w.count++
	t.windows[device] = w
	return true
}

func omniTelemetryTruncate(s string) string {
	r := []rune(s)
	if len(r) > omniTelemetryMaxString {
		return string(r[:omniTelemetryMaxString])
	}
	return s
}

// omniTelemetryProps keeps primitive values only, at most 20 keys (lowest
// names first, so the cut is deterministic), with strings cut to 200 runes.
func omniTelemetryProps(in map[string]any) map[string]any {
	keys := make([]string, 0, len(in))
	for k, v := range in {
		switch v.(type) {
		case string, float64, bool, nil:
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) > omniTelemetryMaxProps {
		keys = keys[:omniTelemetryMaxProps]
	}
	out := make(map[string]any, len(keys))
	for _, k := range keys {
		if s, ok := in[k].(string); ok {
			out[omniTelemetryTruncate(k)] = omniTelemetryTruncate(s)
		} else {
			out[omniTelemetryTruncate(k)] = in[k]
		}
	}
	return out
}

func omniTelemetryJSON(e *core.RequestEvent, status int, body any) error {
	return e.JSON(status, body)
}

// POST /api/omni/telemetry — device Bearer credential. Errors use the flat
// {"error": "<code>"} shape the desktop app was written against.
func (t *omniTelemetry) ingest(e *core.RequestEvent) error {
	user, device, f := omniDeviceUser(e)
	if f != nil {
		return omniTelemetryJSON(e, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
	}
	if !t.allow(device.Id) {
		e.Response.Header().Set("Retry-After", "3600")
		return omniTelemetryJSON(e, http.StatusTooManyRequests, map[string]string{"error": "rate_limited"})
	}
	e.Request.Body = http.MaxBytesReader(e.Response, e.Request.Body, omniTelemetryBodyLimit)
	raw, err := io.ReadAll(e.Request.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return omniTelemetryJSON(e, http.StatusRequestEntityTooLarge, map[string]string{"error": "too_large"})
		}
		return omniTelemetryJSON(e, http.StatusBadRequest, map[string]string{"error": "invalid"})
	}
	var body omniTelemetryBody
	if json.Unmarshal(raw, &body) != nil || len(body.Events) < 1 || len(body.Events) > omniTelemetryMaxEvents {
		return omniTelemetryJSON(e, http.StatusBadRequest, map[string]string{"error": "invalid"})
	}
	omniTouchDevice(e.App, device)
	collection, err := e.App.FindCachedCollectionByNameOrId(omniTelemetryCollection)
	if err != nil {
		return omniTelemetryJSON(e, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
	}
	common := body.Common
	dropped := 0
	type pending struct {
		record  *core.Record
		eventID string
	}
	var batch []pending
	for _, event := range body.Events {
		ts, err := time.Parse(time.RFC3339, event.TS)
		if !omniTelemetryNames[event.Name] || err != nil || ts.IsZero() || len(event.EventID) > omniTelemetryMaxID {
			dropped++
			continue
		}
		props := omniTelemetryProps(event.Props)
		if enc, err := json.Marshal(props); err != nil || len(enc) > omniTelemetryMaxProp {
			dropped++
			continue
		}
		record := core.NewRecord(collection)
		record.Set("device", device.Id)
		if user != nil {
			record.Set("user", user.Id)
		}
		record.Set("name", event.Name)
		record.Set("event_id", event.EventID)
		record.Set("ts", ts.UTC().Format("2006-01-02 15:04:05.000Z"))
		record.Set("props", props)
		record.Set("app_version", omniTelemetryTruncate(common.AppVersion))
		record.Set("platform", omniTelemetryTruncate(common.Platform))
		record.Set("arch", omniTelemetryTruncate(common.Arch))
		record.Set("os_version", omniTelemetryTruncate(common.OSVersion))
		record.Set("channel", omniTelemetryTruncate(common.Channel))
		record.Set("install_id", omniTelemetryTruncate(common.InstallID))
		record.Set("session_id", omniTelemetryTruncate(common.SessionID))
		batch = append(batch, pending{record, event.EventID})
	}
	accepted := 0
	err = e.App.RunInTransaction(func(tx core.App) error {
		if f := directoryCheckDeviceWrite(tx, user, device); f != nil {
			return f
		}
		accepted = 0
		for _, p := range batch {
			if p.eventID != "" {
				var n int
				if err := tx.DB().NewQuery("SELECT COUNT(*) FROM " + omniTelemetryCollection + " WHERE device = {:device} AND event_id = {:id}").
					Bind(dbx.Params{"device": device.Id, "id": p.eventID}).Row(&n); err != nil {
					return err
				}
				if n > 0 {
					accepted++
					continue
				}
			}
			if err := tx.Save(p.record); err != nil {
				return err
			}
			accepted++
		}
		return nil
	})
	if err != nil {
		if f, ok := err.(*omniFailure); ok {
			return omniWriteError(e, f)
		}
		e.App.Logger().Warn("omni telemetry: batch not stored", "error", err)
		return omniTelemetryJSON(e, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
	}
	return omniTelemetryJSON(e, http.StatusAccepted, map[string]int{"accepted": accepted, "dropped": dropped})
}

func omniTelemetryCleanup(app core.App) error {
	_, err := app.DB().NewQuery("DELETE FROM " + omniTelemetryCollection + " WHERE created < {:cutoff}").
		Bind(dbx.Params{"cutoff": omniDate(time.Now().Add(-omniTelemetryRetention))}).Execute()
	return err
}
