package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"megamind/node/internal/fake"
	"megamind/node/internal/mcp"
)

const outsideQuote = "Private customer +5511991234567: the invoice is wrong"

// noQuoteAt fails when any call that reached the hub has a word of the quote.
func noQuoteAt(t *testing.T, hub *fake.Server) {
	t.Helper()
	hub.Lock(func() {
		for _, d := range hub.Devices {
			for name, calls := range d.Calls {
				b, _ := json.Marshal(calls)
				for _, word := range []string{"rivate customer", "rivate-customer", "5511991234567", "invoice"} {
					if strings.Contains(string(b), word) {
						t.Errorf("%s took %q to the hub: %.400s", name, word, b)
					}
				}
			}
		}
	})
}

// What a session that read a channel tells another session stays on this
// computer: that one's transcript and answers are not for the hub either.
func TestChannelQuoteHandedToAnotherSession(t *testing.T) {
	hub, h := signedIn(t, "lumen")
	cwd := h.mapped(t, accA, "lumen", "site", t.TempDir())
	ctx := t.Context()
	open := func(pid int, command, origin string) string {
		id := mcp.NewUUID()
		h.open(t, SessionOpen{ID: id, Harness: "pi", Cwd: cwd, PID: 2147483600 + pid, Command: command, Origin: origin, Results: true})
		return id
	}
	transcript := func(id string) {
		h.e.answerHubControl(ctx, id, "lumen", map[string]any{"action": "transcript", "id": "c-" + id})
	}
	reader, peer := open(0, "", ""), open(1, "", "")
	must(t, h.e.addTask(startedTask{TaskView: TaskView{ID: "aaaaaaaaaaaaaaa"}, Command: "hub-open", Company: "lumen", Account: accA}))
	delegated := open(2, "hub-open", "")
	must(t, h.e.keepChannelsPrivate(reader))

	for _, to := range []string{peer, delegated} {
		_, err := h.e.SendLocal(ctx, LocalSend{From: reader, To: to, Body: outsideQuote})
		must(t, err)
		_, err = h.e.Deliver(ctx, to, 0, false, false)
		must(t, err)
		publish(t, h, to, "I read: "+outsideQuote)
		transcript(to)
	}
	// mm answers a company's task by itself with the last words of its session.
	must(t, h.e.ReportResult(ctx, delegated, SessionResult{Outcome: "ended", Text: outsideQuote}))
	h.e.sendTaskResults(ctx)

	team := mcp.NewUUID()
	copied := filepath.Join(h.e.teamsDir(), "lumen-x", "worker")
	must(t, os.MkdirAll(copied, 0o700))
	h.open(t, SessionOpen{ID: team, Harness: "pi", Cwd: copied, PID: 2147483610, Command: "team-open"})
	if _, err := h.e.SendLocal(ctx, LocalSend{From: reader, To: team, Body: outsideQuote}); !errors.Is(err, ErrNotYourSession) {
		t.Errorf("a worker, which reports to the hub, got the quote: %v", err)
	}

	zero := 0
	started, err := h.e.StartLocalSession(ctx, LocalStart{From: reader, Cwd: cwd, Prompt: outsideQuote, WaitS: &zero})
	must(t, err)
	child := open(3, started.CommandID, reader)
	publish(t, h, child, outsideQuote)
	transcript(child)
	fork := open(4, "", "") // pi --fork of the child, in a process of its own
	publish(t, h, fork, outsideQuote)
	transcript(fork)
	// The one that asked still gets its answer, here.
	must(t, h.e.ReportResult(ctx, child, SessionResult{Outcome: "done", Task: started.Task, Text: outsideQuote}))
	page, err := h.e.LocalInbox(ctx, reader, "", 0)
	must(t, err)
	if len(page.Items) != 1 || page.Items[0].Body != outsideQuote {
		t.Errorf("the opener has no answer: %+v", page.Items)
	}
	noQuoteAt(t, hub)
	hub.Lock(func() {
		for _, d := range hub.Devices {
			if len(d.Calls["reply_request"]) != 1 {
				t.Errorf("the company did not hear that its task stopped: %v", d.Calls["reply_request"])
			}
		}
	})
}

// A child of an ordinary session that heard a quote brings it to its opener.
func TestChannelQuoteInAnAnswer(t *testing.T) {
	c := newResultCase(t, true)
	reader := mcp.NewUUID()
	openPi(t, c.harness, SessionOpen{ID: reader})
	must(t, c.e.keepChannelsPrivate(reader))
	_, err := c.e.SendLocal(t.Context(), LocalSend{From: reader, To: c.child, Body: outsideQuote})
	must(t, err)
	must(t, c.report("done", c.task, outsideQuote))
	c.one("done", "reported", outsideQuote)
	if _, err := c.e.LocalTranscript(t.Context(), LocalTranscriptRequest{From: c.from, To: c.from, MaxChars: 1000}); !errors.Is(err, ErrNotYourSession) {
		t.Fatalf("the opener's transcript is not private: %v", err)
	}
}

// pi --fork copies the title too, and says hello before it publishes a turn.
func TestChannelForkTitle(t *testing.T) {
	hub, h := signedIn(t, "lumen")
	cwd := h.mapped(t, accA, "lumen", "site", t.TempDir())
	ctx := t.Context()
	in := SessionOpen{ID: mcp.NewUUID(), Harness: "pi", Cwd: cwd, PID: 2147483600}
	h.open(t, in)
	must(t, h.e.keepChannelsPrivate(in.ID))
	turns := []TranscriptTurn{{"assistant", time.Now(), "The invoice went to the wrong person."}}
	must(t, h.e.PublishTranscript(ctx, in.ID, turns))
	must(t, h.e.CloseSession(ctx, in.ID))

	in.ID, in.PID, in.Label = mcp.NewUUID(), in.PID+1, "Invoice of Private customer"
	h.open(t, in)
	must(t, h.e.PublishTranscript(ctx, in.ID, turns))
	busy := false
	must(t, h.e.HeartbeatSession(ctx, in.ID, SessionHeartbeat{Busy: &busy}))
	noQuoteAt(t, hub)

	// A session that copied nothing keeps its own title.
	in.ID, in.PID, in.Label = mcp.NewUUID(), in.PID+1, "Fix the login page"
	h.open(t, in)
	must(t, h.e.PublishTranscript(ctx, in.ID, []TranscriptTurn{}))
	must(t, h.e.HeartbeatSession(ctx, in.ID, SessionHeartbeat{Busy: &busy}))
	hub.Lock(func() {
		for _, d := range hub.Devices {
			if calls := d.Calls["hello"]; calls[len(calls)-1]["label"] != in.Label {
				t.Errorf("label %v", calls[len(calls)-1]["label"])
			}
		}
	})
}

// mm reports the branch by itself, and an Agent names one after its work.
func TestChannelBranchStaysHere(t *testing.T) {
	hub, h := signedIn(t, "lumen")
	cwd := h.mapped(t, accA, "lumen", "site", t.TempDir())
	git := func(args ...string) {
		out, err := exec.Command("git", append([]string{"-C", cwd}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	git("init", "-q", "-b", "main")
	id := mcp.NewUUID()
	h.open(t, SessionOpen{ID: id, Harness: "pi", Cwd: cwd, PID: 2147483600})
	must(t, h.e.keepChannelsPrivate(id))
	git("checkout", "-q", "-b", "invoice-private-customer")
	busy := false
	must(t, h.e.HeartbeatSession(t.Context(), id, SessionHeartbeat{Busy: &busy}))
	noQuoteAt(t, hub)
	// Resumed outside every project, the session is in the personal area.
	must(t, h.e.CloseSession(t.Context(), id))
	h.mapped(t, accA, "lumen", "site", t.TempDir())
	h.open(t, SessionOpen{ID: id, Harness: "pi", Cwd: cwd, PID: 2147483601})
	if list := h.e.personalSessions(); len(list) != 1 || list[0].Branch != "" {
		t.Errorf("personal area: %+v", list)
	}
}

// An Agent that runs another from its shell is not the person: neither before
// mm looked at who started it, nor when that one announces itself with the open
// command it got from the environment.
func TestChannelShellChildHasNone(t *testing.T) {
	_, h := signedIn(t, "lumen")
	cwd := h.mapped(t, accA, "lumen", "site", t.TempDir())
	birth := time.Now().UTC().Add(-time.Hour)
	h.e.opt.SessionProcessBirth = func(_ context.Context, pid int) (time.Time, error) {
		return birth.Add(time.Duration(pid) * time.Second), nil
	}
	person := startedProcess{parent: 1, path: "/Applications/iTerm.app/Contents/MacOS/iTerm2"}
	rows := table{
		100: {parent: 101, path: "node"}, 101: {parent: 1, path: "bash", env: shellMark + " CLAUDECODE=1 "},
		200: {parent: 201, path: "node"}, 201: person, 300: {parent: 201, path: "node"},
	}
	has := func(id string) bool { return h.e.channelSession(t.Context(), id) != nil }
	open := func(pid int, command string) string {
		in := SessionOpen{ID: mcp.NewUUID(), Harness: "pi", Cwd: cwd, PID: pid, Command: command}
		h.open(t, in)
		return in.ID
	}
	var answers atomic.Bool
	h.e.startedProcess = func(_ context.Context, pid int) (startedProcess, error) {
		if !answers.Load() {
			return startedProcess{}, errors.New("ps does not answer")
		}
		return rows[pid], nil
	}
	unknown := open(100, "")
	if has(unknown) {
		t.Error("read channels before mm knew who started it")
	}
	answers.Store(true)
	if !has(open(200, "")) {
		t.Error("the person's own session has no channels")
	}
	open(200, "hub-open")
	if has(open(300, "hub-open")) {
		t.Error("a session with the environment of a hub's open command read channels")
	}
}

// Whatever a session writes after it read a chat goes out with the header, over
// a restart of mm and after its end, and that of no other session does.
func TestChannelReaderSpeaksAsOutside(t *testing.T) {
	site, h := signedIn(t, "lumen")
	opt := h.e.opt
	var mu sync.Mutex
	said := map[string][]string{}
	client, next := *opt.HTTP, opt.HTTP.Transport
	client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		what := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if what == "mcp" {
			raw, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var rpc struct{ Params struct{ Name string } }
			_ = json.Unmarshal(raw, &rpc)
			what = rpc.Params.Name
		}
		mu.Lock()
		said[what] = append(said[what], r.Header.Get("Megamind-Outside"))
		mu.Unlock()
		return next.RoundTrip(r)
	})
	opt.HTTP = &client
	restart := func() {
		var err error
		h.e, err = New(opt)
		must(t, err)
	}
	restart()
	cwd := h.mapped(t, accA, "lumen", "site", t.TempDir())
	allowChat(t, h, site.URL, "lumen", "site")
	reader := SessionOpen{ID: mcp.NewUUID(), Harness: "pi", Cwd: cwd, PID: 2147483600}
	other := SessionOpen{ID: mcp.NewUUID(), Harness: "pi", Cwd: cwd, PID: 2147483601}
	h.open(t, reader)
	h.open(t, other)
	ctx := t.Context()
	note := func(id string) mcp.CallParams {
		meta, _ := json.Marshal(map[string]string{mcp.SessionMeta: id})
		return mcp.CallParams{Name: "send_message", Arguments: map[string]json.RawMessage{"to": jsonString("board"), "body": jsonString("The totals are wrong")}, Meta: meta}
	}
	writes := func(when, id, want string) {
		t.Helper()
		_, err := h.e.MCPHub(ctx, "lumen", "tools/call", note(id))
		must(t, err)
		mu.Lock()
		defer mu.Unlock()
		if got := said["send_message"]; len(got) != 1 || got[0] != want {
			t.Errorf("%s: header %q, want %q", when, got, want)
		}
		delete(said, "send_message")
	}
	writes("before it read", reader.ID, "")
	_, err := h.e.MCPChannels(ctx, reader.ID).Read(ctx, mcp.ChannelRequest{})
	must(t, err)
	writes("after it read", reader.ID, "1")
	writes("another session", other.ID, "")
	restart()
	h.open(t, reader)
	h.open(t, other)
	writes("after a restart", reader.ID, "1")
	writes("another session after a restart", other.ID, "")

	// An answer that mm held goes out after the session is gone.
	must(t, h.e.CloseSession(ctx, reader.ID))
	call := note(reader.ID)
	h.e.outbox.items = map[string]*outboxEntry{"out_1": {Account: accA, Server: site.URL, Call: call, Item: OutboxItem{ID: "out_1", Company: "lumen", RequestID: "req_1", Status: "done", Result: "the answer"}}}
	_, _ = h.e.SendOutbox(ctx, "out_1", nil)
	must(t, h.e.sendTaskResult(ctx, startedTask{TaskView: TaskView{ID: "aaaaaaaaaaaaaaa", Child: reader.ID, State: taskDone}, Account: accA, Company: "lumen"}))
	mu.Lock()
	defer mu.Unlock()
	for _, what := range []string{"reply", "reply_request"} {
		if got := said[what]; len(got) != 1 || got[0] != "1" {
			t.Errorf("%s after the end: header %q", what, got)
		}
	}
}
