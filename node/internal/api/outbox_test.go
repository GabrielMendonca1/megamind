package api

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"megamind/node/internal/engine"
	"megamind/node/internal/mcp"
)

// manualTimers stands in for the outbox hold: a scheduled auto-send runs only
// when the test fires it, so no step races a real clock.
type manualTimers struct {
	mu      sync.Mutex
	pending []*manualTimer
}

type manualTimer struct {
	d       time.Duration
	f       func()
	stopped bool
	fired   bool
}

func (m *manualTimers) after(d time.Duration, f func()) engine.Timer {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := &manualTimer{d: d, f: f}
	m.pending = append(m.pending, t)
	return &manualStop{m, t}
}

type manualStop struct {
	m *manualTimers
	t *manualTimer
}

func (s *manualStop) Stop() bool {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	was := !s.t.stopped && !s.t.fired
	s.t.stopped = true
	return was
}

// live counts the scheduled sends neither stopped nor fired.
func (m *manualTimers) live() []*manualTimer {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*manualTimer
	for _, t := range m.pending {
		if !t.stopped && !t.fired {
			out = append(out, t)
		}
	}
	return out
}

// fireAll runs every live scheduled send, as if its hold elapsed.
func (m *manualTimers) fireAll(t *testing.T) int {
	t.Helper()
	live := m.live()
	for _, timer := range live {
		m.mu.Lock()
		timer.fired = true
		m.mu.Unlock()
		timer.f()
	}
	return len(live)
}

// outboxHub plays the company: it lists the open requests, takes the replies
// and refuses req_reject.
type outboxHub struct {
	mu      sync.Mutex
	open    []map[string]any
	replies []map[string]any
}

func (h *outboxHub) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/lumen/me/requests") {
		_ = json.NewEncoder(w).Encode(map[string]any{"items": h.open})
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/api/lumen/mcp" {
		w.WriteHeader(404)
		return
	}
	var rpc struct {
		ID     any
		Method string
		Params struct {
			Name      string
			Arguments map[string]any
		}
	}
	_ = json.NewDecoder(r.Body).Decode(&rpc)
	result := map[string]any{"ok": true}
	switch args := rpc.Params.Arguments; {
	case rpc.Method == "tools/list":
		result = map[string]any{"tools": mcp.CompanyTools()}
	case rpc.Method == "tools/call" && rpc.Params.Name == "reply_request":
		answer := map[string]any{"id": args["id"], "status": args["status"], "result": args["result"]}
		refused := args["id"] == "req_reject" && args["status"] != "accepted"
		if refused {
			answer = map[string]any{"error": map[string]any{"code": "conflict", "message": "Cannot change request status", "detail": map[string]any{"allowed": []string{"done"}}}}
		} else {
			h.mu.Lock()
			h.replies = append(h.replies, args)
			h.mu.Unlock()
		}
		text, _ := json.Marshal(answer)
		result = map[string]any{"isError": refused, "content": []map[string]any{{"type": "text", "text": string(text)}}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
}

func TestOutboxLifecycleAndAutoSend(t *testing.T) {
	timers := &manualTimers{}
	c, _, hub, _ := startWithOptions(t, nil, func(opt *engine.Options) {
		opt.OutboxHold = 30 * time.Second
		opt.OutboxTimer = timers.after
	})
	cwd := t.TempDir()
	signInMappedSession(t, c, cwd)
	openSession(t, c, sessionA, cwd, "pi", os.Getpid())

	// The enrolled device's own user, so req_self_1 is from the same person.
	var companies []engine.CompanyView
	sessionCall(t, c, "GET", "/v1/companies", nil, &companies)
	company := &outboxHub{}
	for _, r := range [][4]string{
		{"req_other_1", "Checar deploy", "user_danilo", "Danilo"},
		{"req_self_1", "Meu proprio pedido", companies[0].User, "Gabriel"},
		{"req_other_2", "Revisar PR", "user_bernardo", "Bernardo"},
		{"req_sent", "Ainda nao aceito", "user_danilo", "Danilo"},
		{"req_reject", "Hub recusa", "user_danilo", "Danilo"},
		{"req_other_3", "Descartar rascunho", "user_danilo", "Danilo"},
	} {
		company.open = append(company.open, map[string]any{"id": r[0], "title": r[1], "from_owner": r[2], "from_owner_name": r[3]})
	}
	onHub(hub, company.serve)

	reply := func(id, status, result string) string {
		t.Helper()
		var out json.RawMessage
		sessionCall(t, c, "POST", "/mcp?session="+sessionA, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "reply_request", "arguments": map[string]any{"id": id, "status": status, "result": result}}}, &out)
		return string(out)
	}
	// reached is what the hub got, which must be n replies: the last one.
	reached := func(n int, why string) map[string]any {
		t.Helper()
		company.mu.Lock()
		defer company.mu.Unlock()
		if len(company.replies) != n {
			t.Fatalf("%s: the hub has %d replies, want %d: %+v", why, len(company.replies), n, company.replies)
		}
		return company.replies[n-1]
	}
	// drafts is the outbox, which must hold n items.
	drafts := func(n int) engine.OutboxView {
		t.Helper()
		var view engine.OutboxView
		sessionCall(t, c, "GET", "/v1/outbox", nil, &view)
		if len(view.Items) != n {
			t.Fatalf("%d held items, want %d: %+v", len(view.Items), n, view)
		}
		return view
	}
	// quiet fires what is left of the countdowns: nothing.
	quiet := func(why string) {
		t.Helper()
		if live := timers.live(); len(live) != 0 {
			t.Fatalf("%s: %d auto-sends scheduled", why, len(live))
		}
		timers.fireAll(t)
	}

	var st engine.StatusView
	sessionCall(t, c, "GET", "/v1/status", nil, &st)
	if !slices.Contains(st.Features, "outbox_v1") {
		t.Fatalf("expected outbox_v1 in features, got %+v", st.Features)
	}
	events := subscribe(t, c, t.Context(), "")
	outboxEvents := make(chan string, 32)
	go func() {
		for events.Scan() {
			if events.Text() == "event: outbox" && events.Scan() {
				outboxEvents <- events.Text()
			}
		}
	}()

	// A request of the same person passes straight through to the hub.
	reply("req_self_1", "done", "auto ok")
	if got := reached(1, "own request"); got["id"] != "req_self_1" {
		t.Fatalf("expected self reply straight to hub, got %+v", got)
	}
	// So does a status of another person's request that is not final.
	reply("req_other_1", "accepted", "")
	if got := reached(2, "accepted"); got["status"] != "accepted" {
		t.Fatalf("expected accepted straight to hub, got %+v", got)
	}

	// A final reply to another person is held: the agent is told, the outbox
	// lists it, the event stream says so, and it sends itself.
	if text := reply("req_other_1", "done", "deploy validado"); !strings.Contains(text, "held: sends in") || !strings.Contains(text, "stops it") {
		t.Fatalf("expected held agent message, got %s", text)
	}
	reached(2, "draft before its hold ends")
	view := drafts(1)
	if item := view.Items[0]; !view.Auto || item.RequestID != "req_other_1" || item.ToName != "Danilo" || item.SendAt == nil {
		t.Fatalf("unexpected outbox view: %+v", view)
	}
	select {
	case ev := <-outboxEvents:
		if !strings.Contains(ev, `"company":"lumen"`) {
			t.Fatalf("unexpected outbox sse: %s", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for outbox SSE event")
	}
	if live := timers.live(); len(live) != 1 || live[0].d != 30*time.Second {
		t.Fatalf("expected one 30 s auto-send scheduled, got %d", len(live))
	}
	if n := timers.fireAll(t); n != 1 {
		t.Fatalf("fired %d auto-sends, want 1", n)
	}
	if got := reached(3, "hold over"); got["id"] != "req_other_1" || got["result"] != "deploy validado" {
		t.Fatalf("expected auto-sent reply on hub, got %+v", got)
	}

	// Hold stops the countdown; then the person edits and sends.
	reply("req_other_2", "done", "rascunho inicial")
	draft := "/v1/outbox/" + drafts(1).Items[0].ID
	var held engine.OutboxItem
	sessionCall(t, c, "POST", draft+"/hold", nil, &held)
	if held.SendAt != nil {
		t.Fatalf("expected send_at null after hold, got %+v", held)
	}
	quiet("held draft")
	reached(3, "held draft")
	var sent json.RawMessage
	sessionCall(t, c, "POST", draft+"/send", map[string]string{"result": "texto editado pelo Gabriel"}, &sent)
	if got := reached(4, "sent by hand"); got["result"] != "texto editado pelo Gabriel" || !strings.Contains(string(sent), "texto editado pelo Gabriel") {
		t.Fatalf("expected edited text on hub, got %+v; answer %s", got, sent)
	}

	// Without auto a new draft waits for the person, who discards it.
	var settings engine.OutboxSettingsView
	sessionCall(t, c, "PUT", "/v1/outbox/settings", map[string]bool{"auto": false}, &settings)
	reply("req_other_3", "failed", "nao consegui rodar")
	if view = drafts(1); settings.Auto || view.Auto || view.Items[0].SendAt != nil {
		t.Fatalf("expected auto=false and send_at=null, got %+v %+v", settings, view)
	}
	quiet("auto=false")
	reached(4, "auto=false")
	sessionCall(t, c, "DELETE", "/v1/outbox/"+view.Items[0].ID, nil, nil)
	drafts(0)
	reached(4, "discarded draft")

	// A final reply to a never-accepted request takes one call: the hub
	// accepts sent -> done.
	reply("req_sent", "done", "feito sem aceitar antes")
	view = drafts(1)
	sessionCall(t, c, "POST", "/v1/outbox/"+view.Items[0].ID+"/send", map[string]any{}, &sent)
	if got := reached(5, "never accepted"); view.Items[0].RequestID != "req_sent" || got["status"] != "done" || !strings.Contains(string(sent), "feito sem aceitar antes") {
		t.Fatalf("send of a never-accepted request: %+v %s", got, sent)
	}

	// A hub refusal never loses the reply: 409 and the draft stays held.
	reply("req_reject", "done", "nao pode")
	rejected := drafts(1).Items[0].ID
	res, body := fetch(t, c, request(t, c, t.Context(), "POST", "/v1/outbox/"+rejected+"/send", strings.NewReader(`{}`)))
	if res.StatusCode != 409 || !strings.Contains(string(body), `"hub_rejected"`) || !strings.Contains(string(body), `"conflict"`) {
		t.Fatalf("expected 409 hub_rejected, got %d: %s", res.StatusCode, body)
	}
	if item := drafts(1).Items[0]; item.ID != rejected || item.SendAt != nil {
		t.Fatalf("refused draft must stay held, got %+v", item)
	}
}
