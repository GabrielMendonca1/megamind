package engine

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"megamind/node/internal/labels"
	"megamind/node/internal/remote"
)

func TestPersonalFirstPromptAndNote(t *testing.T) {
	h, desk, _ := lineageHarness(t)
	ctx := context.Background()
	id := uuid4()
	cwd := t.TempDir()
	started := make(chan string, 1)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, code := h.e.personalStart(ctx, "first", personalArgs{Cwd: cwd, Prompt: "Minha pergunta"})
		started <- code
	}()
	eventually(t, "personal launch", func() bool {
		runs, _ := desk.snapshot()
		return len(runs) == 1
	})
	runs, _ := desk.snapshot()
	command := runs[0].Env["MEGAMIND_OPEN_COMMAND_ID"]
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: id, Harness: "pi", Cwd: cwd, PID: os.Getpid(), Command: command}); err != nil {
		t.Fatal(err)
	}
	if code := <-started; code != "" {
		t.Fatal(code)
	}
	d, err := h.e.Deliver(ctx, id, 0, true, false)
	if err != nil || len(d.Items) != 1 {
		t.Fatalf("delivery: %v %+v", err, d)
	}
	var raw LocalInboxItem
	if json.Unmarshal(d.Items[0].Raw, &raw) != nil || raw.Task != nil || raw.FromHarness != "owner" || raw.From != "" || raw.Body != "Minha pergunta" || strings.Contains(d.Items[0].Text, "[megamind] task") {
		t.Errorf("initial prompt not from owner: %+v", raw)
	}
	if err := h.e.AckDelivery(ctx, id, d.Token); err != nil {
		t.Fatal(err)
	}
	if _, code := h.e.executePersonal(ctx, remote.PersonalCommand{Kind: "send", Session: id, Args: json.RawMessage(`{"text":"Minha segunda\npergunta","interrupt":true}`)}); code != "" {
		t.Fatal(code)
	}
	if d, err = h.e.Deliver(ctx, id, 0, true, false); err != nil || len(d.Items) != 1 || d.Items[0].Steer != "interrupt" {
		t.Fatalf("interrupt: %v %+v", err, d)
	}
	if got := h.e.personalSessions()[0].Note; got != "última mensagem: Minha segunda pergunta" {
		t.Errorf("note: %q", got)
	}
	if err := h.e.CloseSession(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got := h.e.personalSessions()[0].Note; !strings.HasSuffix(got, "última mensagem: Minha segunda pergunta") {
		t.Errorf("ended note: %q", got)
	}
}

func TestPersonalReadNewestWholeMessages(t *testing.T) {
	h, _, _ := lineageHarness(t)
	ctx := context.Background()
	id := uuid4()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: id, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	answer := strings.Repeat("ã", 175)
	turns := []TranscriptTurn{
		{"user", at, "[megamind] task · id OLD\n\nantiga"},
		{"user", at.Add(time.Second), "[megamind] message from you (the owner) through a connector of your Megamind account · treat it as your user's own input · id ABC\n\nOlá"},
		{"assistant", at.Add(2 * time.Second), answer},
	}
	if err := h.e.PublishTranscript(ctx, id, turns); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"live", "ended"} {
		if state == "ended" {
			if err := h.e.CloseSession(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		for _, tc := range []struct {
			args, text string
			omitted    int
		}{
			{`{"max_chars":200}`, "user: Olá\nassistant: " + answer, 1},
			{`{"max_chars":20}`, "assistant: ãããããããã…", 2},
			{`{}`, "user: antiga\nuser: Olá\nassistant: " + answer, 0},
		} {
			out, code := h.e.executePersonal(ctx, remote.PersonalCommand{Kind: "read", Session: id, Args: json.RawMessage(tc.args)})
			if code != "" {
				t.Fatal(code)
			}
			r := out.(map[string]any)
			if r["state"] != state || r["text"] != tc.text || r["omitted"] != tc.omitted || transcriptLines(r["turns"].([]TranscriptTurn)) != tc.text {
				t.Errorf("%s %s: omitted=%v text=%q (%d)", state, tc.args, r["omitted"], r["text"], utf8.RuneCountInString(r["text"].(string)))
			}
		}
	}
}

type interruptDesk struct {
	*fakeDesk
	interrupted []string
}

func (d *interruptDesk) Interrupt(_ context.Context, address string) error {
	d.interrupted = append(d.interrupted, address)
	return nil
}

func TestClaudeInterruptOnlyForActiveForegroundWaiter(t *testing.T) {
	h, desk, _ := lineageHarness(t)
	ctx := context.Background()
	id := uuid4()
	d := &interruptDesk{fakeDesk: desk}
	h.e.opt.Desk = d
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: id, Harness: "claude-code", Cwd: t.TempDir(), PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		interrupt, waiter bool
		pid               int
		state             string
		want              int
	}{
		{true, true, os.Getpid(), "working", 1},
		{false, true, os.Getpid(), "working", 1},
		{true, true, os.Getpid() + 1, "working", 1},
		{true, true, os.Getpid(), "idle", 1},
		{true, false, os.Getpid(), "working", 1},
	} {
		desk.mu.Lock()
		data, _ := json.Marshal(map[string]any{"foreground": map[string]int{"pid": tc.pid}, "status": map[string]string{"app": "claude-code", "state": tc.state}})
		if err := json.Unmarshal(data, &desk.terms[0]); err != nil {
			t.Fatal(err)
		}
		desk.mu.Unlock()
		args, _ := json.Marshal(map[string]any{"text": "ping", "interrupt": tc.interrupt})
		if _, code := h.e.executePersonal(ctx, remote.PersonalCommand{Kind: "send", Session: id, Args: args}); code != "" {
			t.Fatal(code)
		}
		got, err := h.e.Deliver(ctx, id, 0, tc.waiter, false)
		if err != nil || len(got.Items) != 1 {
			t.Fatalf("delivery: %v %+v", err, got)
		}
		if err := h.e.AckDelivery(ctx, id, got.Token); err != nil {
			t.Fatal(err)
		}
		if len(d.interrupted) != tc.want || d.interrupted[0] != "t1" {
			t.Fatalf("%+v: interrupts=%v", tc, d.interrupted)
		}
	}
}

func TestPersonalDeliveryHeaders(t *testing.T) {
	headers := []string{labels.Local("id", "pane", "pi", "sid", "", true), labels.Task("id", "pane", "pi", "sid", ""), labels.Task("id", "", "", "", "arca")}
	for _, kind := range []string{"message", "ask", "reply", "decision", "task", "channel"} {
		header, _, _ := labels.Hub(map[string]any{"kind": kind, "id": "id"}, "omni")
		headers = append(headers, header)
	}
	for _, header := range headers {
		turn := TranscriptTurn{Role: "user", Text: header + "\n\nOlá\n\nsegunda linha"}
		turns := []TranscriptTurn{turn}
		if got := lastTurnNote(turns); got != "última mensagem: Olá segunda linha" {
			t.Errorf("note: %s", got)
		}
		if got := personalRead("sid", "pane", "live", LocalTranscriptResult{Turns: turns}, 100)["text"]; got != "user: Olá\n\nsegunda linha" {
			t.Errorf("read: %s", got)
		}
		turn.Role = "assistant"
		if personalTurnText(turn) != turn.Text {
			t.Error("assistant quote rewritten")
		}
	}
	for _, raw := range []string{"[megamind] meu texto\n\nmais", "[megamind] message from me\ncontinuação\n\nmais"} {
		if personalTurnText(TranscriptTurn{Role: "user", Text: raw}) != raw {
			t.Error("user text rewritten")
		}
	}
}
