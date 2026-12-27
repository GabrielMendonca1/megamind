package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/remote"
)

// What a client publishes of its session loses its credentials in mm, whoever
// reads it: the server, a personal agent, another session of the person. So
// does what mm kept on disk from before.
func TestSessionTextLosesItsCredentials(t *testing.T) {
	raw, err := os.ReadFile("../../../contract/session-text.json")
	must(t, err)
	var cases struct {
		Secrets, Removed, Cut []string
		OlderAgent            []string `json:"older_agent"`
	}
	must(t, json.Unmarshal(raw, &cases))
	leaks := func(where string, shown any) {
		t.Helper()
		text, _ := json.Marshal(shown)
		for _, secret := range cases.Secrets {
			if strings.Contains(string(text), secret) || len(secret) > 11 && strings.Contains(string(text), secret[len(secret)/2:]) {
				t.Errorf("%s shows %q: %.300s", where, secret, text)
			}
		}
	}
	h, id := wholeSession(t, 0)
	texts := slices.Concat(cases.Removed, cases.OlderAgent, cases.Cut)
	for i := 0; i < len(texts); i += 20 {
		turns := []TranscriptTurn{}
		for n, text := range texts[i:min(i+20, len(texts))] {
			turns = append(turns, TranscriptTurn{Role: "assistant", At: time.Now().Add(time.Duration(n) * time.Second), Text: text})
		}
		must(t, h.e.PublishTranscript(context.Background(), id, turns))
		items := []DeliveryItem{}
		for n, turn := range turns[:min(10, len(turns))] {
			items = append(items, DeliveryItem{Key: fmt.Sprint(i, n), Text: "delivered: " + turn.Text})
		}
		h.e.noteReceived(id, items)
		s, err := h.e.findSession(context.Background(), id)
		must(t, err)
		h.e.sessions.mu.Lock()
		kept := h.e.sessionTurnsLocked(s)
		h.e.sessions.mu.Unlock()
		if len(kept) <= len(turns)/2 {
			t.Fatalf("%d turns kept of %d", len(kept), len(turns))
		}
		leaks("memory", kept)
		leaks("the server", hubTranscript(kept))
		read, code := h.e.executePersonal(context.Background(), remote.PersonalCommand{Kind: "read", Session: id})
		if code != "" {
			t.Fatal(code)
		}
		leaks("a personal agent", read)
		for _, turn := range turns {
			leaks("the last message", resultText(turn.Text))
			leaks("the note", lastTurnNote(cleanTurns([]TranscriptTurn{turn})))
		}
	}

	// An old client answers a request for its transcript with one text.
	for _, text := range texts {
		req := &localTranscript{id: "one", target: &localSessionState{}, deadline: time.Now().Add(time.Minute), limit: 24000, result: make(chan transcriptResult, 1)}
		h.e.sessions.mu.Lock()
		h.e.sessions.transcripts[req.id] = req
		h.e.sessions.mu.Unlock()
		h.e.CompleteLocalTranscript(req.id, text)
		leaks("another session", (<-req.result).text)
	}

	// Answers that an older mm left in the inbox of a session, on disk.
	s, err := h.e.findSession(context.Background(), id)
	must(t, err)
	h.e.sessions.mu.Lock()
	items := []LocalInboxItem{}
	for i, text := range texts {
		items = append(items, LocalInboxItem{ID: fmt.Sprint(i), Body: text, Result: &TaskView{Text: text}, seq: uint64(i + 1)})
	}
	s.cursorKey, s.nextItem, s.inbox = strings.Repeat("A", 26), uint64(len(items)), nil
	err = h.e.saveLocalInbox(s, items, 0, 0)
	if err == nil {
		err = h.e.loadLocalInbox(s, nil)
	}
	kept := s.inbox
	h.e.sessions.mu.Unlock()
	must(t, err)
	if len(kept) != len(texts) {
		t.Fatalf("%d answers read of %d", len(kept), len(texts))
	}
	leaks("the inbox on disk", kept)

	tasks := []*startedTask{}
	for i, text := range texts {
		tasks = append(tasks, &startedTask{TaskView: TaskView{ID: fmt.Sprintf("%015x", i), State: taskDone, Text: text}})
	}
	raw, err = json.Marshal(tasks)
	must(t, err)
	must(t, os.WriteFile(h.e.startedTasksPath(), raw, 0o600))
	h.e.loadStartedTasks()
	h.e.sessions.mu.Lock()
	defer h.e.sessions.mu.Unlock()
	if len(h.e.sessions.started) != len(texts) {
		t.Fatalf("%d tasks read of %d", len(h.e.sessions.started), len(texts))
	}
	leaks("the tasks on disk", h.e.sessions.started)
}
