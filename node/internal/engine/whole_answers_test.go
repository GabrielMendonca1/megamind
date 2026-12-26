package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"megamind/node/internal/mcp"
	"megamind/node/internal/remote"
)

func wholeSession(t *testing.T, wait time.Duration) (*harness, string) {
	t.Helper()
	h, _, _ := lineageHarness(t)
	h.e.opt.TurnTextWait = wait
	id := mcp.NewUUID()
	if _, err := h.e.OpenSession(context.Background(), SessionOpen{ID: id, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	return h, id
}

func publish(t *testing.T, h *harness, id, text string) {
	t.Helper()
	if err := h.e.PublishTranscript(context.Background(), id, []TranscriptTurn{{"user", time.Now(), "Pergunta"}, {"assistant", time.Now().Add(time.Second), text}}); err != nil {
		t.Fatal(err)
	}
}

// pessoal_ler and read_session return a long answer from its first word.
func TestLongAnswerKeepsItsBeginning(t *testing.T) {
	h, id := wholeSession(t, 0)
	answer := "COMECO " + strings.Repeat("palavra ", 1500) + "FIM"
	publish(t, h, id, answer)
	out, code := h.e.executePersonal(context.Background(), remote.PersonalCommand{Kind: "read", Session: id, Args: json.RawMessage(`{"max_chars":24000}`)})
	if code != "" || !strings.HasSuffix(out.(map[string]any)["text"].(string), "assistant: "+answer) {
		t.Fatalf("pessoal_ler cut the answer: %s", code)
	}
	local, err := h.e.LocalTranscript(context.Background(), LocalTranscriptRequest{From: id, To: id, MaxChars: 24000})
	if err != nil || !strings.HasSuffix(local.Text, "assistant: "+answer) {
		t.Fatalf("read_session cut the answer: %v", err)
	}
	// A smaller read keeps the beginning and marks the cut.
	out, _ = h.e.executePersonal(context.Background(), remote.PersonalCommand{Kind: "read", Session: id, Args: json.RawMessage(`{"max_chars":500}`)})
	if text := out.(map[string]any)["text"].(string); !strings.HasPrefix(text, "assistant: COMECO") || !strings.HasSuffix(text, "…") {
		t.Fatalf("short read: %.80q", text)
	}
}

func TestTranscriptLimits(t *testing.T) {
	h, id := wholeSession(t, 0)
	turn := func(n int) TranscriptTurn { return TranscriptTurn{"assistant", time.Now(), strings.Repeat("é", n)} }
	for _, tc := range []struct {
		turns []TranscriptTurn
		want  error
	}{
		{[]TranscriptTurn{turn(maxTurnRunes), turn(maxTurnRunes)}, nil},
		{[]TranscriptTurn{turn(maxTurnRunes + 1)}, ErrSessionInput},
		{[]TranscriptTurn{turn(maxTurnRunes), turn(maxTurnRunes), turn(1)}, ErrSessionInput},
	} {
		if err := h.e.PublishTranscript(context.Background(), id, tc.turns); !errors.Is(err, tc.want) {
			t.Fatalf("%d turns: %v, want %v", len(tc.turns), err, tc.want)
		}
	}
}

// The hub refuses more than 64 KiB: old turns go first, and an answer that
// alone is too large is cut at its end.
func TestHubTranscriptFits(t *testing.T) {
	old := TranscriptTurn{"user", time.Now(), strings.Repeat("a", 22000)}
	last := TranscriptTurn{"assistant", time.Now(), "COMECO" + strings.Repeat("b", 20000)}
	rows := hubTranscript([]TranscriptTurn{old, old, old, last})
	if len(rows) != 2 || rows[1]["text"] != last.Text || jsonSize(rows) > 64<<10 {
		t.Fatalf("%d rows, %d bytes", len(rows), jsonSize(rows))
	}
	last.Text = "COMECO" + strings.Repeat("😀", maxTurnRunes-6)
	rows = hubTranscript([]TranscriptTurn{old, last})
	if len(rows) != 1 || jsonSize(rows) > 64<<10 || !strings.HasPrefix(rows[0]["text"].(string), "COMECO") || !utf8.ValidString(rows[0]["text"].(string)) {
		t.Fatalf("%d rows, %d bytes", len(rows), jsonSize(rows))
	}
	if rows := hubTranscript(nil); len(rows) != 0 {
		t.Fatal(rows)
	}
}

func busyNow(t *testing.T, h *harness, id string) bool {
	t.Helper()
	v, ok := sessionView(h, id)
	if !ok {
		t.Fatal("session gone")
	}
	return v.Busy
}

// The end of a turn shows only with its text, for a client that says idle
// first; at once for one that publishes first.
func TestTurnEndWaitsForItsText(t *testing.T) {
	h, id := wholeSession(t, time.Hour)
	beat(t, h, id, true)
	beat(t, h, id, false)
	beat(t, h, id, false) // the periodic heartbeat does not end the wait
	if !busyNow(t, h, id) || !h.e.personalSessions()[0].Busy {
		t.Fatal("the turn ended before its text")
	}
	publish(t, h, id, "primeira")
	if busyNow(t, h, id) || h.e.personalSessions()[0].Busy {
		t.Fatal("still busy with the text here")
	}
	beat(t, h, id, true)
	publish(t, h, id, "segunda")
	beat(t, h, id, false)
	if busyNow(t, h, id) {
		t.Fatal("held although the text came first")
	}
	// A new turn during the wait is one more turn, with its own text.
	beat(t, h, id, true)
	beat(t, h, id, false)
	beat(t, h, id, true)
	publish(t, h, id, "no meio")
	if !busyNow(t, h, id) {
		t.Fatal("a snapshot ended a turn that goes on")
	}
}

func TestTurnEndWaitIsBounded(t *testing.T) {
	h, id := wholeSession(t, 30*time.Millisecond)
	beat(t, h, id, true)
	beat(t, h, id, false)
	for deadline := time.Now().Add(5 * time.Second); busyNow(t, h, id); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("busy for ever without a transcript")
		}
	}
}
