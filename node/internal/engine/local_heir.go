package engine

import (
	"context"
	"crypto/rand"
	"time"

	"megamind/node/internal/labels"
)

// send_message to a local session follows the hub's addressing rule: a session id reaches exactly
// that session; once it has ended, its heir, the live local session of the
// same company and project (the same folder when it had no project), with the
// latest human input. Never a session of another project. Without an heir mm
// opens one in that folder through launchAgent (visible in the Desktop) and the
// message is its first prompt.
//
// Accounts: an heir is only a session of the ended session's account, and
// only a sender of that same account reaches it. A send from another
// account's session is refused with ErrNotYourSession: mm neither picks an
// heir nor opens a session in a folder of another account.

const maxEndedLocal = 256

type endedLocalSession struct {
	account               string
	company, project, cwd string
	at                    time.Time
	// A personal session stays listed, ended, for a while (personal.go).
	harness, label string
	opened         time.Time
	turns          []TranscriptTurn
}

// recordEndedLocked remembers where a closing session worked. Caller holds
// e.sessions.mu.
func (e *Engine) recordEndedLocked(s *localSessionState) {
	if len(e.sessions.ended) >= maxEndedLocal {
		oldest, at := "", time.Time{}
		for id, ended := range e.sessions.ended {
			if oldest == "" || ended.at.Before(at) {
				oldest, at = id, ended.at
			}
		}
		delete(e.sessions.ended, oldest)
	}
	ended := endedLocalSession{account: s.account, company: s.company, project: s.project, cwd: s.in.Cwd, at: e.opt.Now()}
	if s.company == "" {
		ended.harness, ended.label, ended.opened = s.in.Harness, s.label, s.opening
		ended.turns = e.sessionTurnsLocked(s)
	}
	e.sessions.ended[s.in.ID] = ended
}

// localHeir looks up the ended session and its heir together. If there is no
// heir, the sender may open one only in the folder checked here.
func (e *Engine) localHeir(id string, from *localSessionState) (*localSessionState, endedLocalSession, error) {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	ended, ok := e.sessions.ended[id]
	if !ok {
		return nil, ended, ErrSessionNotFound
	}
	if ended.account != from.account {
		return nil, ended, ErrNotYourSession
	}
	var best *localSessionState
	for _, s := range e.readyLocked() { // sorted by id, the tie breaker
		if s == from || s.in.ID == id || s.account != ended.account || s.company != ended.company {
			continue
		}
		if s.project != ended.project || ended.project == "" && s.in.Cwd != ended.cwd {
			continue
		}
		if best == nil || s.inputTime().After(best.inputTime()) {
			best = s
		}
	}
	if best == nil && ended.cwd == "" {
		return nil, ended, ErrSessionNotFound
	}
	return best, ended, nil
}

func (s *localSessionState) inputTime() time.Time {
	if s.lastInput == nil {
		return time.Time{}
	}
	return *s.lastInput
}

// otherOwner reports whether the session id (live, else ended) is bound to
// another account than s. An id mm does not know is not another owner.
func (e *Engine) otherOwner(s *localSessionState, id string) bool {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	if other := e.sessions.all[id]; other != nil {
		return !sameOwner(s, other)
	}
	ended, ok := e.sessions.ended[id]
	return ok && ended.account != s.account
}

// openForEnded starts a session in the ended session's folder with the
// message as its first prompt, labelled like any local message.
func (e *Engine) openForEnded(ctx context.Context, from *localSessionState, in LocalSend, ended endedLocalSession) (LocalSent, error) {
	id := rand.Text()
	prompt := labels.Local(id, from.in.Label, from.in.Harness, from.in.ID, in.ReplyTo, in.Ask, false) + "\n\n" + in.Body
	wait := 0
	started, err := e.StartLocalSession(ctx, LocalStart{From: from.in.ID, Cwd: ended.cwd, Prompt: prompt, Title: "Megamind: message for an ended session", WaitS: &wait, message: true})
	if err != nil {
		return LocalSent{}, err
	}
	return LocalSent{ID: id, State: "opening", Project: ended.project, Command: started.CommandID}, nil
}
