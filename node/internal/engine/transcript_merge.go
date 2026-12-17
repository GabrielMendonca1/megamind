package engine

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// Both ends of a conversation. A client's transcript snapshot holds the
// turns its Agent keeps as user and assistant messages; what mm delivers
// (the owner's messages through a connector, local and hub items) enters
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
		turn.Text = lastRunes(turn.Text, 400)
		s.received = append(s.received, receivedTurn{item.Key, turn})
	}
	if extra := len(s.received) - maxReceivedTurns; extra > 0 {
		s.received = slices.Delete(s.received, 0, extra)
	}
}

// sessionTurnsLocked is the session's transcript with the deliveries the
// client's snapshot does not already show, in time order. Store lock held.
func (e *Engine) sessionTurnsLocked(s *localSessionState) []TranscriptTurn {
	out := append([]TranscriptTurn(nil), s.transcript...)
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

// sameTurnText: a client clips turns to their last 400 code points, and the
// delivered text carries mm's label line before the body.
func sameTurnText(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	return strings.HasSuffix(a, lastRunes(b, 200)) || strings.HasSuffix(b, lastRunes(a, 200))
}

func lastRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[len(r)-n:])
}

// transcriptLines renders turns as "role: text" lines.
func transcriptLines(turns []TranscriptTurn) string {
	lines := make([]string, len(turns))
	for i, t := range turns {
		lines[i] = t.Role + ": " + t.Text
	}
	return strings.Join(lines, "\n")
}
