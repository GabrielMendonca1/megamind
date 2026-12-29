package engine

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"megamind/node/internal/redact"
)

// Both ends of a conversation. A client's transcript snapshot holds the
// turns its Agent keeps as user and assistant messages; what mm delivers
// (the owner's messages, local and hub items) enters
// the Agent as custom messages that some clients leave out. mm keeps the
// last deliveries it handed to each session and merges them in, as the
// user's side, so a transcript shows the whole conversation.

const maxReceivedTurns = 20

type receivedTurn struct {
	key  string
	turn TranscriptTurn
}

// noteReceived records the items of one delivery handed to session id.
func (e *Engine) noteReceived(id string, items []DeliveryItem) {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	s := e.sessions.all[id]
	if s == nil {
		return
	}
	now := e.opt.Now().UTC()
	for _, item := range items {
		if item.Text == "" || slices.ContainsFunc(s.received, func(r receivedTurn) bool { return r.key == item.Key }) {
			continue
		}
		turn := TranscriptTurn{Role: "user", At: now, Text: item.Text}
		if s.company == "" && item.Source == "local" {
			// Strip before clipping: otherwise a long message can leave a
			// fragment of the delivery label at the start of the snapshot.
			turn.Text = personalTurnText(turn)
		}
		turn.Text = clipChars(redact.Text(turn.Text), maxTurnRunes)
		s.received = append(s.received, receivedTurn{item.Key, turn})
	}
	if extra := len(s.received) - maxReceivedTurns; extra > 0 {
		s.received = slices.Delete(s.received, 0, extra)
	}
}

// cleanTurns are the turns without credentials: older clients leave some in.
func cleanTurns(turns []TranscriptTurn) []TranscriptTurn {
	out := make([]TranscriptTurn, len(turns))
	for i, t := range turns {
		t.Text = redact.Text(t.Text)
		out[i] = t
	}
	return out
}

// sessionTurnsLocked is the session's transcript with the deliveries the
// client's snapshot does not already show, in time order. Store lock held.
func (e *Engine) sessionTurnsLocked(s *localSessionState) []TranscriptTurn {
	if s.channelPrivate {
		return nil // never export quotes, including a session reopened outside its old project
	}
	out := make([]TranscriptTurn, 0, len(s.transcript)+len(s.received))
	out = append(out, s.transcript...)
	for _, r := range s.received {
		if slices.ContainsFunc(s.transcript, func(t TranscriptTurn) bool { return sameTurnText(t.Text, r.turn.Text) }) {
			continue
		}
		out = append(out, r.turn)
	}
	slices.SortStableFunc(out, func(a, b TranscriptTurn) int { return a.At.Compare(b.At) })
	if len(out) > 2*maxReceivedTurns {
		out = out[len(out)-2*maxReceivedTurns:]
	}
	return out
}

// sameTurnText: an older client clips turns to their last 400 code points, and the
// delivered text carries mm's label line before the body.
func sameTurnText(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	return strings.HasSuffix(a, lastRunes(b, 200)) || strings.HasSuffix(b, lastRunes(a, 200))
}

func lastRunes(s string, n int) string {
	// A comparison only needs the tail, even for a 24,000-character turn.
	start := len(s)
	for start > 0 && n > 0 {
		_, width := utf8.DecodeLastRuneInString(s[:start])
		start -= width
		n--
	}
	if start > 0 && !utf8.ValidString(s[start:]) {
		return string([]rune(s[start:]))
	}
	return s[start:]
}

// transcriptLines renders turns as "role: text" lines.
func transcriptLines(turns []TranscriptTurn) string {
	lines := make([]string, len(turns))
	for i, t := range turns {
		lines[i] = t.Role + ": " + t.Text
	}
	return strings.Join(lines, "\n")
}

// hubTranscriptBytes keeps a transcript under the hub's limit (64 KiB of
// JSON): it refuses a larger one whole.
const hubTranscriptBytes = 60 << 10

// hubTranscript renders the newest turns that fit. Only the newest turn is
// ever cut, at its end, so an answer keeps its beginning.
func hubTranscript(turns []TranscriptTurn) []map[string]any {
	room := hubTranscriptBytes
	first := len(turns)
	rows := make([]map[string]any, len(turns))
	for first > 0 {
		t := turns[first-1]
		row := map[string]any{"role": t.Role, "at": t.At.UTC().Format(time.RFC3339), "text": t.Text}
		size := jsonSize(row)
		for first == len(turns) && size > room {
			t.Text = lastRunesHead(t.Text, utf8.RuneCountInString(t.Text)*9/10)
			row["text"] = t.Text
			size = jsonSize(row)
		}
		if size > room {
			break
		}
		room -= size + 1
		first--
		rows[first] = row
	}
	return rows[first:]
}

func jsonSize(v any) int {
	b, _ := json.Marshal(v)
	return len(b)
}
