package engine

import (
	"strings"
	"testing"
	"time"
)

func TestSessionTurnsMergeBothEnds(t *testing.T) {
	e := &Engine{}
	e.opt.Now = time.Now
	at := time.Date(2026, 12, 16, 18, 51, 0, 0, time.UTC)
	s := &localSessionState{}
	s.received = []receivedTurn{{"local:A", TranscriptTurn{Role: "user", At: at, Text: "[megamind] message from you (the owner)\n\nTeste rápido: responda ok"}}}
	s.transcript = []TranscriptTurn{{Role: "assistant", At: at.Add(time.Second), Text: "ok, recebido"}}
	turns := e.sessionTurnsLocked(s)
	if len(turns) != 2 || turns[0].Role != "user" || turns[1].Role != "assistant" {
		t.Fatalf("turns: %+v", turns)
	}
	if text := transcriptExcerpt(turns, 1000).Text; !strings.Contains(text, "user: [megamind]") || !strings.Contains(text, "assistant: ok, recebido") {
		t.Fatalf("text: %q", text)
	}
	// A client that already shows the delivered message keeps one copy.
	s.transcript = append([]TranscriptTurn{{Role: "user", At: at, Text: "[megamind] message from you (the owner)\n\nTeste rápido: responda ok"}}, s.transcript...)
	if turns := e.sessionTurnsLocked(s); len(turns) != 2 {
		t.Fatalf("duplicate: %+v", turns)
	}
}

func TestPersonalEntryLabels(t *testing.T) {
	opened := time.Date(2026, 12, 16, 15, 50, 0, 0, time.Local)
	got := personalEntry("id", "pi", personalLabel("pi · megamind", "desde", opened), "/x", "", "idle", false, lastTurnNote([]TranscriptTurn{{Role: "user", Text: "corrija\n o item 5"}}), "")
	if got.Label != "pi · megamind · desde 15:50" || got.Note != "última mensagem: corrija o item 5" {
		t.Fatalf("entry: %+v", got)
	}
	long := personalEntry("id", "pi", strings.Repeat("a", 90), "", "", "idle", false, "", "")
	if len([]rune(long.Label)) != 80 {
		t.Fatalf("long label: %q", long.Label)
	}
}
