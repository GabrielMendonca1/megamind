package engine

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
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
	token  string
	until  time.Time
	local  string            // local inbox cursor
	hubs   map[string]string // company -> hub cursor
	keys   []string
	cancel bool
}

type deliveryState struct {
	mu      sync.Mutex
	pending map[string]*pendingDelivery // session -> outstanding
	waiters map[string]uint64           // session -> latest waiter generation
	gen     uint64
	noticed map[string]map[string]bool // session -> held item keys already shown
	poke    map[string]chan struct{}
	hubDue  map[string]bool // session -> read its hubs now (pushed)
}

func (d *deliveryState) init() {
	if d.pending == nil {
		d.pending = map[string]*pendingDelivery{}
		d.waiters = map[string]uint64{}
		d.noticed = map[string]map[string]bool{}
		d.poke = map[string]chan struct{}{}
		d.hubDue = map[string]bool{}
	}
}

// pokeDeliveries wakes the waiters of every session registered in company.
func (e *Engine) pokeDeliveries(company string) {
	var ids []string
	defer func() {
		if len(ids) > 0 {
			// Clients that poll their hubs themselves (Pi) can read now.
			e.Bus.Publish("hub_inbox", map[string]any{"company": company, "session_ids": ids})
		}
	}()
	for _, s := range e.readySessions() {
		if !s.usesHub(company) {
			continue
		}
		ids = append(ids, s.in.ID)
		d := &e.delivery
		d.mu.Lock()
		d.init()
		id := s.in.ID
		if ch := d.poke[id]; ch != nil {
			d.hubDue[id] = true
			close(ch)
			d.poke[id] = make(chan struct{})
		}
		d.mu.Unlock()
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
	d := &e.delivery
	var gen uint64
	if waiter {
		d.mu.Lock()
		d.init()
		d.gen++
		gen = d.gen
		d.waiters[id] = gen
		if ch := d.poke[id]; ch != nil {
			close(ch)
		}
		d.poke[id] = make(chan struct{})
		d.mu.Unlock()
	}
	deadline := time.Now().Add(wait)
	nextHub := time.Time{}
	for {
		if waiter {
			d.mu.Lock()
			current := d.waiters[id] == gen
			d.mu.Unlock()
			if !current {
				return Delivery{}, ErrDeliverySuperseded
			}
		}
		var out Delivery
		var err error
		d.mu.Lock()
		d.init()
		pushed := d.hubDue[id]
		delete(d.hubDue, id)
		d.mu.Unlock()
		readHub := pushed || time.Now().After(nextHub)
		out, err = e.collect(ctx, id, readHub, notices)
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
		d.mu.Lock()
		d.init()
		poke := d.poke[id]
		d.mu.Unlock()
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
	d := &e.delivery
	d.mu.Lock()
	d.init()
	if p := d.pending[id]; p != nil && time.Now().Before(p.until) {
		d.mu.Unlock()
		return Delivery{Items: []DeliveryItem{}}, nil
	}
	delete(d.pending, id)
	d.mu.Unlock()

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
			label = labels.Local(item.ID, item.FromLabel, item.FromHarness, item.From, item.ReplyTo, item.Ask)
		}
		di := DeliveryItem{Key: "local:" + item.ID, Source: "local", Kind: "message", ID: item.ID, Label: label, Text: label + "\n\n" + nonEmpty(item.Body), Wake: true, Raw: raw}
		if item.Steer != nil {
			di.Steer = item.Steer.Mode
		}
		out.Items = append(out.Items, di)
	}
	if readHub {
		for _, company := range e.sessionCompanies(ctx, id) {
			items, cursor, held, err := e.readHub(ctx, id, company)
			if err != nil {
				e.logf("mm: deliver %s read: %v", company, err)
				continue
			}
			if cursor != "" && len(items) > 0 {
				p.hubs[company] = cursor
			}
			for _, item := range items {
				if str(item["kind"]) == "control" {
					e.answerHubControl(ctx, id, company, item)
					continue
				}
				label, text, ok := labels.Hub(item, company)
				if !ok {
					continue
				}
				raw, _ := json.Marshal(item)
				kind, _ := item["kind"].(string)
				itemID, _ := item["id"].(string)
				di := DeliveryItem{Key: "hub:" + company + ":" + kind + ":" + itemID, Source: "hub", Company: company, Kind: kind, ID: itemID, Label: label, Text: text, Wake: item["wake"] != false, Raw: raw}
				if steer, ok := item["steer"].(map[string]any); ok {
					di.Steer, _ = steer["mode"].(string)
				}
				out.Items = append(out.Items, di)
			}
			for _, h := range held {
				if !notices {
					break
				}
				key := company + ":" + str(h["kind"]) + ":" + str(h["id"])
				d.mu.Lock()
				if d.noticed[id] == nil {
					d.noticed[id] = map[string]bool{}
				}
				seen := d.noticed[id][key]
				d.noticed[id][key] = true
				d.mu.Unlock()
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
		p.token = ""
		_ = e.commitDelivery(ctx, id, p)
		return out, nil
	}
	p.token = randomToken()
	p.until = time.Now().Add(deliveryLease)
	for _, it := range out.Items {
		p.keys = append(p.keys, it.Key)
	}
	out.Token = p.token
	d.mu.Lock()
	d.pending[id] = p
	d.mu.Unlock()
	return out, nil
}

// AckDelivery commits a delivery after its items entered the client's
// context. Retrying with the same token is safe.
func (e *Engine) AckDelivery(ctx context.Context, id, token string) error {
	id = strings.ToLower(id)
	if token == "" {
		return ErrSessionInput
	}
	d := &e.delivery
	d.mu.Lock()
	d.init()
	p := d.pending[id]
	if p == nil || p.token != token {
		d.mu.Unlock()
		return nil // already committed, or expired and handed out again
	}
	d.mu.Unlock()
	err := e.commitDelivery(ctx, id, p)
	if err == nil {
		d.mu.Lock()
		if d.pending[id] == p {
			delete(d.pending, id)
		}
		d.mu.Unlock()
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
		args := map[string]json.RawMessage{"cursor": jsonString(cursor)}
		reply, err := e.MCPHub(ctx, company, "tools/call", mcp.CallParams{Name: "read_inbox", Arguments: args, Meta: sessionMeta(id)})
		if err == nil && (len(reply.Error) > 0 || toolFailed(reply.Result)) {
			err = errors.New("hub refused the delivery receipt")
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		delete(p.hubs, company)
	}
	return errors.Join(errs...)
}

func (e *Engine) sessionCompanies(ctx context.Context, id string) []string {
	ident, err := e.SessionIdentity(ctx, id)
	if err != nil {
		return nil
	}
	var out []string
	for company, st := range ident.Hubs {
		if st.State == "mirrored" {
			out = append(out, company)
		}
	}
	if ident.Company != "" && !slices.Contains(out, ident.Company) {
		out = append(out, ident.Company)
	}
	for _, company := range e.personalHubsOf(ctx, id) {
		if !slices.Contains(out, company) {
			out = append(out, company)
		}
	}
	slices.Sort(out)
	return out
}

func (e *Engine) readHub(ctx context.Context, id, company string) ([]map[string]any, string, []map[string]any, error) {
	args := map[string]json.RawMessage{"cursor": jsonString("")}
	reply, err := e.MCPHub(ctx, company, "tools/call", mcp.CallParams{Name: "read_inbox", Arguments: args, Meta: sessionMeta(id)})
	if err != nil {
		return nil, "", nil, err
	}
	if len(reply.Error) > 0 || toolFailed(reply.Result) {
		return nil, "", nil, errors.New("hub read failed")
	}
	var page struct {
		Items  []map[string]any `json:"items"`
		Cursor string           `json:"cursor"`
		Held   []map[string]any `json:"waiting_for_project"`
	}
	if err := json.Unmarshal(toolPayload(reply.Result), &page); err != nil {
		return nil, "", nil, err
	}
	return page.Items, page.Cursor, page.Held, nil
}

// toolPayload returns structuredContent, or the JSON in the first text item.
func toolPayload(result json.RawMessage) []byte {
	var r struct {
		Structured json.RawMessage `json:"structuredContent"`
		Content    []struct {
			Type, Text string
		} `json:"content"`
	}
	if json.Unmarshal(result, &r) != nil {
		return nil
	}
	if len(r.Structured) > 0 && string(r.Structured) != "null" {
		return r.Structured
	}
	for _, c := range r.Content {
		if c.Type == "text" {
			return []byte(c.Text)
		}
	}
	return nil
}

func toolFailed(result json.RawMessage) bool {
	var r struct {
		IsError bool `json:"isError"`
	}
	return json.Unmarshal(result, &r) == nil && r.IsError
}

func jsonString(s string) json.RawMessage { b, _ := json.Marshal(s); return b }

func str(v any) string { s, _ := v.(string); return s }

func nonEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(no text)"
	}
	return s
}

func randomToken() string { return "dlv_" + strings.ToLower(rand.Text()) }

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
	args := map[string]json.RawMessage{"session_id": jsonString(id), "command_id": jsonString(command)}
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
				rows := make([]map[string]any, 0, len(turns))
				for _, t := range turns {
					rows = append(rows, map[string]any{"role": t.Role, "at": t.At.UTC().Format(time.RFC3339), "text": t.Text})
				}
				result = map[string]any{"ok": true, "transcript": rows}
			}
		}
	}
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
	args := map[string]json.RawMessage{"session_id": jsonString(id), "command_id": jsonString(command)}
	for k, v := range result {
		args[k], _ = json.Marshal(v)
	}
	if _, err := e.MCPHub(ctx, company, "tools/call", mcp.CallParams{Name: "command_result", Arguments: args}); err != nil {
		e.logf("mm: %s close answer: %v", company, err)
	}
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
		birth, err := e.sessionProcessBirth(ctx, s.in.PID)
		if err != nil || !birth.Equal(s.knownBirth()) {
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
