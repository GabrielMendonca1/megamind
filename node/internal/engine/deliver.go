package engine

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"megamind/node/internal/labels"
	"megamind/node/internal/mcp"
)

// Delivery into live sessions (§10): everything that arrives for a session,
// local and from every hub it is registered in, as labelled items ready for
// the model, committed only when the client says they entered its context.
//
// One delivery is outstanding per session at a time: until it is
// acknowledged or its lease runs out nothing else is handed out, so two
// consumers of the same session (a prompt hook and a background waiter)
// never receive the same item. An unacknowledged delivery is handed out
// again after the lease, because the items may never have reached the model.

var ErrDeliverySuperseded = errors.New("a newer waiter took over this session")

const deliveryLease = 45 * time.Second

// DeliveryItem is one item ready for the model.
type DeliveryItem struct {
	Key     string          `json:"key"`
	Source  string          `json:"source"` // local or hub
	Company string          `json:"company,omitempty"`
	Kind    string          `json:"kind"`
	ID      string          `json:"id"`
	Label   string          `json:"label"`
	Text    string          `json:"text"`
	Wake    bool            `json:"wake"`
	Steer   string          `json:"steer,omitempty"`
	Raw     json.RawMessage `json:"raw"`
}

type Delivery struct {
	Token   string         `json:"token,omitempty"`
	Items   []DeliveryItem `json:"items"`
	Notices []string       `json:"notices,omitempty"`
}

type pendingDelivery struct {
	token string
	until time.Time
	local string            // local inbox cursor
	hubs  map[string]string // company -> hub cursor
}

// deliveryState outlives a session: a client closes and opens the same one on
// a reload.
type deliveryState struct {
	mu       sync.Mutex
	sessions map[string]*sessionDelivery
	gen      uint64
}

type sessionDelivery struct {
	pending *pendingDelivery // outstanding
	waiter  uint64           // latest waiter generation, 0 for none
	poke    chan struct{}    // closed to wake the waiter; nil without one
	hubDue  bool             // read its hubs now (pushed)
	noticed map[string]bool  // held items already shown
}

// of is the state of a session. d.mu must be held.
func (d *deliveryState) of(id string) *sessionDelivery {
	s := d.sessions[id]
	if s == nil {
		s = &sessionDelivery{noticed: map[string]bool{}}
		if d.sessions == nil {
			d.sessions = map[string]*sessionDelivery{}
		}
		d.sessions[id] = s
	}
	return s
}

// wake ends the wait of the current waiter, if any.
func (s *sessionDelivery) wake() {
	if s.poke != nil {
		close(s.poke)
		s.poke = make(chan struct{})
	}
}

// pokeDeliveries wakes the waiters of every session registered in company.
func (e *Engine) pokeDeliveries(company string) {
	var ids []string
	for _, s := range e.readySessions() {
		if !s.usesHub(company) {
			continue
		}
		ids = append(ids, s.in.ID)
		e.delivery.mu.Lock()
		if d := e.delivery.of(s.in.ID); d.poke != nil {
			d.hubDue = true
			d.wake()
		}
		e.delivery.mu.Unlock()
	}
	if len(ids) > 0 {
		// Clients that poll their hubs themselves (Pi) can read now.
		e.Bus.Publish("hub_inbox", map[string]any{"company": company, "session_ids": ids})
	}
}

// Deliver returns what arrived for the session. With wait it blocks up to
// wait for something; a waiter is superseded by a newer waiter of the same
// session (the client re-armed it), which then returns ErrDeliverySuperseded.
func (e *Engine) Deliver(ctx context.Context, id string, wait time.Duration, waiter, notices bool) (Delivery, error) {
	id = strings.ToLower(id)
	if _, err := e.findSession(ctx, id); err != nil {
		return Delivery{}, err
	}
	store := &e.delivery
	var gen uint64
	if waiter {
		store.mu.Lock()
		store.gen++
		gen = store.gen
		d := store.of(id)
		d.waiter = gen
		if d.poke == nil {
			d.poke = make(chan struct{})
		} else {
			d.wake()
		}
		store.mu.Unlock()
	}
	deadline := time.Now().Add(wait)
	nextHub := time.Time{}
	for {
		store.mu.Lock()
		d := store.of(id)
		superseded, pushed := waiter && d.waiter != gen, d.hubDue
		if !superseded {
			d.hubDue = false
		}
		store.mu.Unlock()
		if superseded {
			return Delivery{}, ErrDeliverySuperseded
		}
		readHub := pushed || time.Now().After(nextHub)
		out, err := e.collect(ctx, id, readHub, notices)
		if readHub {
			nextHub = time.Now().Add(10 * time.Second)
		}
		if err == nil && len(out.Items) > 0 {
			e.noteReceived(id, out.Items)
			if waiter && slices.ContainsFunc(out.Items, func(item DeliveryItem) bool { return item.Steer == "interrupt" }) {
				e.interruptClaude(ctx, id)
			}
		}
		if err != nil || len(out.Items) > 0 || len(out.Notices) > 0 || !time.Now().Before(deadline) {
			return out, err
		}
		// Sleep until a local message arrives, the next hub poll, a newer
		// waiter or the deadline.
		s, err := e.findSession(ctx, id)
		if err != nil {
			return Delivery{}, err
		}
		e.sessions.mu.Lock()
		changed := s.changed
		e.sessions.mu.Unlock()
		store.mu.Lock()
		poke := d.poke
		store.mu.Unlock()
		until := min(time.Until(deadline), time.Until(nextHub))
		timer := time.NewTimer(max(until, 50*time.Millisecond))
		select {
		case <-ctx.Done():
			timer.Stop()
			return Delivery{}, ctx.Err()
		case <-changed:
		case <-poke:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// collect builds one delivery, or none while another is outstanding.
func (e *Engine) collect(ctx context.Context, id string, readHub, notices bool) (Delivery, error) {
	store := &e.delivery
	store.mu.Lock()
	d := store.of(id)
	leased := d.pending != nil && time.Now().Before(d.pending.until)
	if !leased {
		d.pending = nil
	}
	store.mu.Unlock()
	if leased {
		return Delivery{Items: []DeliveryItem{}}, nil
	}

	out := Delivery{Items: []DeliveryItem{}}
	p := &pendingDelivery{hubs: map[string]string{}}
	page, err := e.LocalInbox(ctx, id, "", 0)
	if err != nil {
		return Delivery{}, err
	}
	if len(page.Items) > 0 {
		p.local = page.Cursor
	}
	for _, item := range page.Items {
		if item.Control != nil {
			// Transcript controls need the client's own transcript; a client
			// without one is answered by the 10 s target_busy fallback.
			continue
		}
		raw, _ := json.Marshal(item)
		label := item.Label
		if label == "" {
			label = localLabel(item)
		}
		di := DeliveryItem{Key: "local:" + item.ID, Source: "local", Kind: "message", ID: item.ID, Label: label, Text: label + "\n\n" + nonEmpty(item.Body), Wake: true, Raw: raw}
		if item.Steer != nil {
			di.Steer = item.Steer.Mode
		}
		out.Items = append(out.Items, di)
	}
	if readHub {
		for _, company := range e.sessionCompanies(ctx, id) {
			page, err := e.inboxPage(ctx, id, company, "")
			if err != nil {
				e.logf("mm: deliver %s read: %v", company, err)
				continue
			}
			if page.Cursor != "" && len(page.Items) > 0 {
				p.hubs[company] = page.Cursor
			}
			for _, item := range page.Items {
				if str(item["kind"]) == "control" {
					e.answerHubControl(ctx, id, company, item)
					continue
				}
				label, text, ok := labels.Hub(item, company)
				if !ok {
					continue
				}
				raw, _ := json.Marshal(item)
				kind, itemID := str(item["kind"]), str(item["id"])
				di := DeliveryItem{Key: "hub:" + company + ":" + kind + ":" + itemID, Source: "hub", Company: company, Kind: kind, ID: itemID, Label: label, Text: text, Wake: item["wake"] != false, Raw: raw}
				if steer, ok := item["steer"].(map[string]any); ok {
					di.Steer = str(steer["mode"])
				}
				out.Items = append(out.Items, di)
			}
			for _, h := range page.Held {
				if !notices {
					break
				}
				key := company + ":" + str(h["kind"]) + ":" + str(h["id"])
				store.mu.Lock()
				seen := d.noticed[key]
				d.noticed[key] = true
				store.mu.Unlock()
				if !seen {
					if h["company"] == nil {
						h["company"] = company
					}
					out.Notices = append(out.Notices, labels.Held(h))
				}
			}
		}
	}
	if p.local == "" && len(p.hubs) == 0 {
		return out, nil
	}
	// Commit pages that held only controls right away; nothing to show.
	if len(out.Items) == 0 {
		_ = e.commitDelivery(ctx, id, p)
		return out, nil
	}
	p.token = "dlv_" + strings.ToLower(rand.Text())
	p.until = time.Now().Add(deliveryLease)
	out.Token = p.token
	store.mu.Lock()
	d.pending = p
	store.mu.Unlock()
	return out, nil
}

// AckDelivery commits a delivery after its items entered the client's
// context. Retrying with the same token is safe.
func (e *Engine) AckDelivery(ctx context.Context, id, token string) error {
	id = strings.ToLower(id)
	if token == "" {
		return ErrSessionInput
	}
	store := &e.delivery
	store.mu.Lock()
	d := store.of(id)
	p := d.pending
	store.mu.Unlock()
	if p == nil || p.token != token {
		return nil // already committed, or expired and handed out again
	}
	err := e.commitDelivery(ctx, id, p)
	if err == nil {
		store.mu.Lock()
		if d.pending == p {
			d.pending = nil
		}
		store.mu.Unlock()
	}
	return err
}

func (e *Engine) commitDelivery(ctx context.Context, id string, p *pendingDelivery) error {
	var errs []error
	if p.local != "" {
		if err := e.AckLocal(ctx, id, p.local); err != nil {
			errs = append(errs, err)
		} else {
			p.local = ""
		}
	}
	for company, cursor := range p.hubs {
		// read_inbox with the page's cursor marks that page delivered.
		if _, err := e.inboxPage(ctx, id, company, cursor); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(p.hubs, company)
	}
	return errors.Join(errs...)
}

// sessionCompanies are the companies whose hub may hold something for a session.
func (e *Engine) sessionCompanies(ctx context.Context, id string) []string {
	s, err := e.findSession(ctx, id)
	if err != nil {
		return nil
	}
	s.op.Lock()
	defer s.op.Unlock()
	out := slices.Collect(maps.Keys(s.personalHubs))
	for company, registration := range s.hubs {
		if registration.state.State == "mirrored" {
			out = append(out, company)
		}
	}
	if s.company != "" {
		out = append(out, s.company)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// inboxPage reads a session's inbox on a hub from cursor, which marks the page
// that had it delivered.
func (e *Engine) inboxPage(ctx context.Context, id, company, cursor string) (page hubInbox, err error) {
	args := map[string]json.RawMessage{"cursor": jsonString(cursor)}
	reply, err := e.MCPHub(ctx, company, "tools/call", mcp.CallParams{Name: "read_inbox", Arguments: args, Meta: sessionMeta(id)})
	if err != nil {
		return page, err
	}
	payload, failed := toolPayload(reply.Result)
	if len(reply.Error) > 0 || failed {
		return page, errors.New("hub refused to read the inbox")
	}
	if cursor == "" {
		err = json.Unmarshal(payload, &page)
	}
	return page, err
}

type hubInbox struct {
	Items  []map[string]any `json:"items"`
	Cursor string           `json:"cursor"`
	Held   []map[string]any `json:"waiting_for_project"`
}

// toolPayload returns the structuredContent of a tool result, or the JSON in
// its first text item, and whether the tool failed.
func toolPayload(result json.RawMessage) (payload []byte, failed bool) {
	var r struct {
		IsError    bool            `json:"isError"`
		Structured json.RawMessage `json:"structuredContent"`
		Content    []struct {
			Type, Text string
		} `json:"content"`
	}
	if json.Unmarshal(result, &r) != nil {
		return nil, false
	}
	if len(r.Structured) > 0 && string(r.Structured) != "null" {
		return r.Structured, r.IsError
	}
	for _, c := range r.Content {
		if c.Type == "text" {
			return []byte(c.Text), r.IsError
		}
	}
	return nil, r.IsError
}

func jsonString(s string) json.RawMessage { b, _ := json.Marshal(s); return b }

func str(v any) string { s, _ := v.(string); return s }

func nonEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(no text)"
	}
	return s
}

// Audit appends one JSON line (event, time, fields; never message content)
// to <root>/mm/logs/audit.jsonl.
func (e *Engine) Audit(event string, fields map[string]any) {
	rec := map[string]any{"event": event, "at": e.opt.Now().UTC().Format(time.RFC3339)}
	for k, v := range fields {
		rec[k] = v
	}
	b, _ := json.Marshal(rec)
	f, err := os.OpenFile(filepath.Join(e.opt.Layout.Logs(), "audit.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		e.logf("mm: audit: %v", err)
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

// answerHubControl answers an operator control (§10 hub controls) for a
// session mm delivers to: transcript with the snapshot the client published
// (already redacted by it) and the messages mm delivered to it, close by
// ending the session for its owner (owner_close.go).
func (e *Engine) answerHubControl(ctx context.Context, id, company string, item map[string]any) {
	command := str(item["command_id"])
	if command == "" {
		command = str(item["id"])
	}
	if command == "" {
		return
	}
	result := map[string]any{"ok": false, "error_code": "unsupported"}
	if str(item["action"]) == "close" {
		// The owner's close (owner_close.go) runs apart: ending the session
		// ends this delivery too.
		e.bg.Add(1)
		go func() {
			defer e.bg.Done()
			e.answerHubClose(context.WithoutCancel(ctx), id, company, command)
		}()
		return
	}
	if str(item["action"]) == "transcript" {
		if s, err := e.findSession(ctx, id); err == nil {
			e.sessions.mu.Lock()
			turns := e.sessionTurnsLocked(s)
			e.sessions.mu.Unlock()
			if len(turns) > 0 {
				result = map[string]any{"ok": true, "transcript": hubTranscript(turns)}
			}
		}
	}
	e.answerCommand(ctx, id, company, command, result)
}

func (e *Engine) answerCommand(ctx context.Context, id, company, command string, result map[string]any) {
	result["session_id"], result["command_id"] = id, command
	args := map[string]json.RawMessage{}
	for k, v := range result {
		args[k], _ = json.Marshal(v)
	}
	if _, err := e.MCPHub(ctx, company, "tools/call", mcp.CallParams{Name: "command_result", Arguments: args}); err != nil {
		e.logf("mm: %s control answer: %v", company, err)
	}
}

// answerHubClose closes a session at its owner's request through a hub
// control and reports the outcome to that hub.
func (e *Engine) answerHubClose(ctx context.Context, id, company, command string) {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	result := map[string]any{"ok": true}
	s, err := e.findSession(ctx, id)
	if err == nil {
		_, err = e.ownerClose(ctx, s, company+" close", true)
	}
	if err != nil && !errors.Is(err, ErrSessionNotFound) {
		e.logf("mm: %s close %s: %v", company, id, err)
		result = map[string]any{"ok": false, "error_code": "not_closable"}
	}
	e.answerCommand(ctx, id, company, command, result)
}

// Claude Code's asyncRewake hook can wake an idle session but cannot stop
// its current turn. Interrupt only a verified, working foreground Claude
// before handing the waiter its message. Else keep normal hook delivery.
// Pi owns cancellation itself; prompt and stop hooks never interrupt.
func (e *Engine) interruptClaude(ctx context.Context, id string) {
	desk, ok := e.opt.Desk.(interface {
		Interrupt(context.Context, string) error
	})
	if !ok {
		return
	}
	e.sessions.mu.Lock()
	s := e.sessions.all[id]
	e.sessions.mu.Unlock()
	if s == nil || s.in.Harness != "claude-code" || s.knownBirth().IsZero() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	terms, err := e.opt.Desk.List(ctx)
	if err != nil {
		return
	}
	for _, term := range terms {
		if term.State != "live" || term.Foreground == nil || term.Foreground.PID != s.in.PID || term.Status.App != "claude-code" || term.Status.State != "working" {
			continue
		}
		p, err := e.process(ctx, s.in.PID)
		if err != nil || !p.birth.Equal(s.knownBirth()) {
			return
		}
		if err := desk.Interrupt(ctx, term.Address); err != nil {
			e.logf("mm: Claude interrupt: %v", err)
		}
		return
	}
}

// sessionMeta names the caller's session on a hub call (never an argument).
func sessionMeta(id string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{mcp.SessionMeta: id})
	return b
}
