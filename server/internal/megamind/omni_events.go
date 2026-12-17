package megamind

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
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
}
type omniEventSubscription struct {
	personChat bool
	events     chan omniEvent
	done       chan struct{}
	owner      string
	role       int
	hash       string
}

type omniEvents struct {
	disabled bool
	mu       sync.Mutex
	subs     map[string]map[*omniEventSubscription]struct{}
	digestAt map[string]time.Time
}

func newOmniEvents() *omniEvents {
	return &omniEvents{subs: map[string]map[*omniEventSubscription]struct{}{}, digestAt: make(map[string]time.Time)}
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
		events: make(chan omniEvent, omniEventBuffer), done: make(chan struct{}),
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

func (b *omniEvents) disable() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.disabled = true
	for device, subs := range b.subs {
		for sub := range subs {
			b.remove(device, sub)
		}
	}
}

func (b *omniEvents) closeOwner(owner string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for device, subs := range b.subs {
		for sub := range subs {
			if sub.owner == owner {
				b.remove(device, sub)
			}
		}
	}
}

func (b *omniEvents) unsubscribe(deviceID string, sub *omniEventSubscription) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.remove(deviceID, sub)
}

func (b *omniEvents) deviceChanged(device *core.Record, deleted bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.subs[device.Id] {
		if deleted || omniDeviceStatus(device) != "active" || sub.hash != device.GetString("credential_hash") || sub.owner != device.GetString("owner") {
			b.remove(device.Id, sub)
		}
	}
}

func (b *omniEvents) userChanged(user *core.Record, deleted bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	role := omniEventRole(user)
	for id, subs := range b.subs {
		for sub := range subs {
			if sub.owner != user.Id {
				continue
			}
			if deleted || role < sub.role {
				b.remove(id, sub)
			} else {
				sub.role = role
			}
		}
	}
}

// publish never blocks: a client that cannot keep up simply misses the hint
// and falls back to its periodic inbox poll.
func (b *omniEvents) publish(deviceIDs []string, event omniEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, id := range deviceIDs {
		for sub := range b.subs[id] {
			select {
			case sub.events <- event:
			default:
			}
		}
	}
}

func (b *omniEvents) publishDigest(device string, event omniEvent) {
	if device == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if len(b.subs[device]) == 0 || now.Sub(b.digestAt[device]) < 5*time.Second {
		return
	}
	// Bound limiter storage to devices that currently have subscriptions.
	for id, at := range b.digestAt {
		if now.Sub(at) >= 5*time.Second {
			delete(b.digestAt, id)
		}
	}
	b.digestAt[device] = now
	for sub := range b.subs[device] {
		select {
		case sub.events <- event:
		default:
		}
	}
}

// bind wires the collection writes to the stream. Every write path (tools,
// web approval, expiry cron) goes through these hooks.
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
	app.OnRecordAfterCreateSuccess("mm_priority_events").BindFunc(func(e *core.RecordEvent) error {
		// Shared project data: notify all connected, authenticated device streams.
		b.mu.Lock()
		ids := make([]string, 0, len(b.subs))
		for id := range b.subs {
			ids = append(ids, id)
		}
		b.mu.Unlock()
		b.publish(ids, omniEvent{"priority", e.Record.Id})
		return e.Next()
	})
	app.OnRecordAfterCreateSuccess(omniCommands).BindFunc(func(e *core.RecordEvent) error {
		if e.Record.GetString("kind") != "open" {
			b.publish([]string{e.Record.GetString("device")}, omniEvent{"control", e.Record.Id})
		} else {
			// The desktop app polls its commands on any event.
			b.publish([]string{e.Record.GetString("device")}, omniEvent{"command", e.Record.Id})
		}
		return e.Next()
	})
	app.OnRecordAfterCreateSuccess("mm_messages", "mm_requests").BindFunc(func(e *core.RecordEvent) error {
		kind := "message"
		if e.Record.Collection().Name == "mm_requests" {
			if e.Record.GetString("board_state") != "" {
				if e.Record.GetString("board_state") == "open" && omniCollab(e.App) && e.Record.GetString("to_value") != "unassigned" {
					b.publish(omniTargetDevices(e.App, e.Record.GetString("to_kind"), e.Record.GetString("to_value")), omniEvent{"task", e.Record.Id})
				}
				return e.Next()
			}
			kind = "request"
		}
		if omniThreadedDirect(e.Record) {
			// Actor-only replies wait for an explicit read. A held session
			// reply must not wake any device until its origin reads it.
			if e.Record.GetString("to_kind") != "session" || omniAddressDelivery(e.App, e.Record)["state"] == "held" {
				return e.Next()
			}
		}
		ids := omniTargetDevices(e.App, e.Record.GetString("to_kind"), e.Record.GetString("to_value"))
		if e.Record.GetString("to_kind") == "actor" {
			if a, _ := omniFindPersonSession(e.App, e.Record, e.Record.GetString("to_value"), omniPersonRecordKind(e.Record), e.Record.Id, time.Now()); a != nil && !slices.Contains(ids, a.GetString("device")) {
				ids = append(ids, a.GetString("device"))
			}
		}
		if kind == "request" {
			ids = omniRequestDevices(e.App, ids, e.Record.GetString("to_owner"))
		}
		b.publish(ids, omniEvent{kind, e.Record.Id})
		return e.Next()
	})
	app.OnRecordAfterUpdateSuccess("mm_requests").BindFunc(func(e *core.RecordEvent) error {
		if e.Record.GetString("board_state") == "open" && omniCollab(e.App) && e.Record.GetString("to_value") != "unassigned" && e.Record.GetDateTime("acked_at").IsZero() {
			b.publish(omniTargetDevices(e.App, e.Record.GetString("to_kind"), e.Record.GetString("to_value")), omniEvent{"task", e.Record.Id})
		}
		if e.Record.GetString("board_state") == "" && e.Record.GetString("status") == "accepted" && e.Record.GetString("to_kind") == "actor" && e.Record.GetDateTime("acked_at").IsZero() {
			// Accepted in the app: wake the session that will receive it.
			if a, _ := omniFindPersonSession(e.App, e.Record, e.Record.GetString("to_value"), omniPersonRecordKind(e.Record), e.Record.Id, time.Now()); a != nil {
				b.publish([]string{a.GetString("device")}, omniEvent{"request", e.Record.Id})
			}
		}
		if e.Record.GetString("board_state") == "" && e.Record.GetString("status") != "sent" {
			// The requester is the one waiting for the answer.
			ids := omniTargetDevices(e.App, "session", e.Record.GetString("from_session"))
			ids = omniRequestDevices(e.App, ids, e.Record.GetString("to_owner"), e.Record.GetString("from_owner"))
			b.publish(ids, omniEvent{"request_update", e.Record.Id})
		}
		return e.Next()
	})
	// Person clients watch the conversation, not the agent wake queue. Hint
	// them even for a post with no wakes. Old streams get no new event kinds.
	app.OnRecordAfterCreateSuccess("mm_chat_messages").BindFunc(func(e *core.RecordEvent) error {
		b.personPost(e.App, e.Record)
		return e.Next()
	})
	// Wake the selected device and the actor's desktop notification views.
	publishChat := func(e *core.RecordEvent) error {
		if e.Record.GetBool("digest") {
			if e.Record.GetDateTime("handled_at").IsZero() {
				b.publishDigest(e.Record.GetString("device"), omniEvent{"chat", e.Record.Id})
			}
			return e.Next()
		}
		ids := []string{}
		if device := e.Record.GetString("device"); device != "" {
			ids = append(ids, device)
		}
		ids = omniRequestDevices(e.App, ids, e.Record.GetString("recipient"))
		b.publish(ids, omniEvent{"chat", e.Record.Id})
		return e.Next()
	}
	app.OnRecordAfterCreateSuccess("mm_chat_wakes").BindFunc(publishChat)
	app.OnRecordAfterUpdateSuccess("mm_chat_wakes").BindFunc(func(e *core.RecordEvent) error {
		if e.Record.Original().GetDateTime("handled_at").IsZero() && !e.Record.GetDateTime("handled_at").IsZero() {
			return publishChat(e)
		}
		return e.Next()
	})
	app.OnRecordAfterUpdateSuccess("mm_messages", "mm_requests").BindFunc(func(e *core.RecordEvent) error {
		if e.Record.Original().GetDateTime("handled_at").IsZero() && !e.Record.GetDateTime("handled_at").IsZero() {
			kind := "message"
			if e.Record.Collection().Name == "mm_requests" {
				kind = "request"
			}
			address, value := e.Record.GetString("to_kind"), e.Record.GetString("to_value")
			b.publish(omniTargetDevices(e.App, address, value), omniEvent{kind, e.Record.Id})
		}
		return e.Next()
	})
	// Auto-approved records must wake old clients on creation, not just update.
	approvalDecision := func(e *core.RecordEvent) error {
		if e.Record.GetString("status") != "pending" {
			b.publish([]string{e.Record.GetString("device")}, omniEvent{"approval_decision", e.Record.Id})
		}
		return e.Next()
	}
	app.OnRecordAfterCreateSuccess("mm_approvals").BindFunc(approvalDecision)
	app.OnRecordAfterUpdateSuccess("mm_approvals").BindFunc(approvalDecision)
}

// publishPerson hints the person streams (Desktop) of the given owners.
func (b *omniEvents) publishPerson(owners []string, event omniEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, subs := range b.subs {
		for sub := range subs {
			if !sub.personChat || !slices.Contains(owners, sub.owner) {
				continue
			}
			select {
			case sub.events <- event:
			default:
			}
		}
	}
}

func (b *omniEvents) personPost(app core.App, message *core.Record) {
	var members []string
	if id := message.GetString("space"); id != "" {
		space, f := spaceRecord(app, id)
		if f != nil {
			return
		}
		members = space.GetStringSlice("members")
	}
	privateOwner := ""
	if key := message.GetString("room_id"); key != "" {
		room, err := app.FindFirstRecordByFilter("mm_projects", "key = {:key}", dbx.Params{"key": key})
		if err != nil {
			return
		}
		privateOwner = room.GetString("private_owner")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, subs := range b.subs {
		for sub := range subs {
			if !sub.personChat || (privateOwner != "" && sub.owner != privateOwner) {
				continue
			}
			if !slices.Contains(members, sub.owner) && !omniChatChannelMember(message, sub.owner) {
				continue
			}
			select {
			case sub.events <- omniEvent{"person_chat", message.Id}:
			default:
			}
		}
	}
}

// Wake all active devices for user inbox/outbox views, not just the addressed
// session's machine. Deduplicate to keep one hint per stream and write.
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
	defer b.unsubscribe(device.Id, sub)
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
	done := e.Request.Context().Done()
	for {
		select {
		case <-done:
			return nil
		case <-sub.done:
			return nil
		case <-keepalive.C:
			if !valid() {
				return nil
			}
			setDeadline()
			if _, err := fmt.Fprint(e.Response, ": keepalive\n\n"); err != nil {
				return nil
			}
		case event := <-sub.events:
			select {
			case <-sub.done:
				return nil
			default:
			}
			payload, err := json.Marshal(event)
			if err != nil {
				continue
			}
			setDeadline()
			if _, err := fmt.Fprintf(e.Response, "event: %s\ndata: %s\n\n", event.Kind, payload); err != nil {
				return nil
			}
		}
		if err := e.Flush(); err != nil {
			return nil
		}
		clearDeadline()
	}
}
