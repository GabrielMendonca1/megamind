package megamind

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Server-sent events for agent devices. The stream carries only {kind, id}:
// the Pi client reacts by calling inbox, so no payload is duplicated here and
// nothing is exposed that the device could not already read.
// The web UI does not use this route; it subscribes to the PB realtime API.
const (
	omniEventBuffer = 32
	// v6: a device runs many panes at once, each with its own stream. The one
	// past the limit gets 429 and falls back to polling.
	omniEventsPerDevice = 16
	omniKeepalive       = 25 * time.Second
)

type omniEvent struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	// Project of a changed board post ("" is the whole company).
	Project *string `json:"project,omitempty"`
}
type omniEventSubscription struct {
	personChat bool
	done       chan struct{}
	owner      string
	role       int
	hash       string
}

type omniEvents struct {
	disabled bool
	mu       sync.Mutex
	subs     map[string]map[*omniEventSubscription]struct{}
}

func newOmniEvents() *omniEvents {
	return &omniEvents{subs: map[string]map[*omniEventSubscription]struct{}{}}
}

func omniEventRole(user *core.Record) int {
	switch user.GetString("role") {
	case "admin":
		return 3
	case "user":
		return 2
	case "readonly":
		return 1
	default:
		return 0
	}
}

func (b *omniEvents) subscribe(user, device *core.Record, personChat bool) *omniEventSubscription {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.disabled || len(b.subs[device.Id]) >= omniEventsPerDevice {
		return nil
	}
	if b.subs[device.Id] == nil {
		b.subs[device.Id] = map[*omniEventSubscription]struct{}{}
	}
	sub := &omniEventSubscription{
		done:       make(chan struct{}),
		personChat: personChat, owner: user.Id, role: omniEventRole(user), hash: device.GetString("credential_hash"),
	}
	b.subs[device.Id][sub] = struct{}{}
	return sub
}

// Called with mu held. Keep cancellation separate from the event buffer so
// a disconnected stream does not drain any queued hints.
func (b *omniEvents) remove(deviceID string, sub *omniEventSubscription) {
	if _, ok := b.subs[deviceID][sub]; !ok {
		return
	}
	close(sub.done)
	delete(b.subs[deviceID], sub)
	if len(b.subs[deviceID]) == 0 {
		delete(b.subs, deviceID)
	}
}

// drop ends the streams that gone picks.
func (b *omniEvents) drop(gone func(device string, sub *omniEventSubscription) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for device, subs := range b.subs {
		for sub := range subs {
			if gone(device, sub) {
				b.remove(device, sub)
			}
		}
	}
}

func (b *omniEvents) disable() {
	b.mu.Lock()
	b.disabled = true
	b.mu.Unlock()
	b.drop(func(string, *omniEventSubscription) bool { return true })
}

func (b *omniEvents) closeOwner(owner string) {
	b.drop(func(_ string, sub *omniEventSubscription) bool { return sub.owner == owner })
}

func (b *omniEvents) unsubscribe(sub *omniEventSubscription) {
	b.drop(func(_ string, s *omniEventSubscription) bool { return s == sub })
}

func (b *omniEvents) deviceChanged(device *core.Record, deleted bool) {
	b.drop(func(id string, sub *omniEventSubscription) bool {
		return id == device.Id && (deleted || omniDeviceStatus(device) != "active" || sub.hash != device.GetString("credential_hash") || sub.owner != device.GetString("owner"))
	})
}

func (b *omniEvents) userChanged(user *core.Record, deleted bool) {
	role := omniEventRole(user)
	b.drop(func(_ string, sub *omniEventSubscription) bool {
		if sub.owner != user.Id {
			return false
		}
		lost := deleted || role < sub.role
		sub.role = role
		return lost
	})
}

// omniHint writes a push hint ({kind,id}) for the given audience tokens
// ("d:<device>", "c:<person>", "*"): a row of the events table.
func omniHint(app core.App, kind, id string, audience ...string) {
	eventAppend(app, itemEvent{Item: id, Hint: kind, Audience: audience})
}

// omniRequestDevices adds every active device of owners to ids: an item for a
// person wakes all their machines' views, deduplicated.
func omniRequestDevices(app core.App, ids []string, owners ...string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(ids))
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, id := range ids {
		add(id)
	}
	for _, owner := range owners {
		if owner == "" {
			continue
		}
		devices, err := app.FindAllRecords("mm_devices", dbx.HashExp{"owner": owner})
		if err != nil {
			continue
		}
		for _, device := range devices {
			if omniDeviceStatus(device) == "active" {
				add(device.Id)
			}
		}
	}
	return out
}

// bind closes the streams of a revoked device or a removed user.
func (b *omniEvents) bind(app core.App) {
	app.OnRecordAfterUpdateSuccess("mm_devices").BindFunc(func(e *core.RecordEvent) error {
		b.deviceChanged(e.Record, false)
		return e.Next()
	})
	app.OnRecordAfterDeleteSuccess("mm_devices").BindFunc(func(e *core.RecordEvent) error {
		b.deviceChanged(e.Record, true)
		return e.Next()
	})
	app.OnRecordAfterUpdateSuccess("users").BindFunc(func(e *core.RecordEvent) error {
		b.userChanged(e.Record, false)
		return e.Next()
	})
	app.OnRecordAfterDeleteSuccess("users").BindFunc(func(e *core.RecordEvent) error {
		b.userChanged(e.Record, true)
		return e.Next()
	})
}

// GET /api/omni/events — device Bearer credential, same authentication as the
// MCP route. One line per event, keepalive comments every 25 s.
func (b *omniEvents) stream(e *core.RequestEvent) error {
	user, device, f := omniDeviceUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	sub := b.subscribe(user, device, e.Request.Header.Get("Megamind-Person-API") == "1")
	if sub == nil {
		return omniError(e, "rate_limited")
	}
	defer b.unsubscribe(sub)
	valid := func() bool {
		current, active, f := omniDeviceUser(e)
		return f == nil && active.Id == device.Id && current.Id == user.Id && omniEventRole(current) >= omniEventRole(user)
	}
	// Recheck after subscribing: a hook may have fired between the initial
	// authentication and insertion into the subscription map.
	if !valid() {
		return omniError(e, "unauthenticated")
	}
	omniTouchDevice(e.App, device)
	// Replace the server's fixed write deadline with a short deadline for each
	// frame. Idle streams can stay open; a stalled write cannot keep one alive.
	controller := http.NewResponseController(e.Response)
	setDeadline := func() { _ = controller.SetWriteDeadline(time.Now().Add(omniKeepalive)) }
	setDeadline()
	clearDeadline := func() { _ = controller.SetWriteDeadline(time.Time{}) }
	defer clearDeadline()

	e.Response.Header().Set("Content-Type", "text/event-stream")
	e.Response.Header().Set("Cache-Control", "no-store")
	e.Response.Header().Set("Connection", "keep-alive")
	e.Response.Header().Set("X-Accel-Buffering", "no")
	e.Response.WriteHeader(http.StatusOK)
	if _, err := fmt.Fprint(e.Response, ": connected\n\n"); err != nil {
		return nil
	}
	if err := e.Flush(); err != nil {
		return err // no Flusher: SSE cannot work behind this writer
	}
	clearDeadline()
	keepalive := time.NewTicker(omniKeepalive)
	defer keepalive.Stop()
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	done := e.Request.Context().Done()
	seq, _ := eventsHead(e.App)
	person := ""
	if sub.personChat {
		person = user.Id
	}
	for {
		changed := eventsChanged(e.App)
		hints, err := eventHints(e.App, seq, device.Id, person, omniEventBuffer)
		if err == nil && len(hints) > 0 {
			select {
			case <-sub.done:
				return nil
			default:
			}
			setDeadline()
			for _, h := range hints {
				seq = h.Seq
				if h.Hint == "" {
					continue
				}
				event := omniEvent{Kind: h.Hint, ID: h.Item}
				if h.Hint == "board" {
					event.Project = &h.Project
				}
				payload, _ := json.Marshal(event)
				if _, err := fmt.Fprintf(e.Response, "event: %s\ndata: %s\n\n", h.Hint, payload); err != nil {
					return nil
				}
			}
			if err := e.Flush(); err != nil {
				return nil
			}
			clearDeadline()
			continue
		}
		select {
		case <-done:
			return nil
		case <-sub.done:
			return nil
		case <-changed:
		case <-poll.C:
		case <-keepalive.C:
			if !valid() {
				return nil
			}
			setDeadline()
			if _, err := fmt.Fprint(e.Response, ": keepalive\n\n"); err != nil {
				return nil
			}
			if err := e.Flush(); err != nil {
				return nil
			}
			clearDeadline()
		}
	}
}
