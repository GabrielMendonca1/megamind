package engine

import (
	"time"
)

// local_send follows the hub's addressing rule: a session id reaches exactly
// that session; once it has ended, its heir, the live local session of the
// same company and project (the same folder when it had no project), with the
// latest human input. Never a session of another project. Without an heir the
// sender gets session not found and opens one (session_start) in that project.

const maxEndedLocal = 256

type endedLocalSession struct {
	company, project, cwd string
	at                    time.Time
}

// recordEndedLocked remembers where a closing session worked. Caller holds
// e.sessions.mu.
func (e *Engine) recordEndedLocked(s *localSessionState) {
	if e.sessions.ended == nil {
		e.sessions.ended = map[string]endedLocalSession{}
	}
	if len(e.sessions.ended) >= maxEndedLocal {
		oldest, at := "", time.Time{}
		for id, ended := range e.sessions.ended {
			if oldest == "" || ended.at.Before(at) {
				oldest, at = id, ended.at
			}
		}
		delete(e.sessions.ended, oldest)
	}
	e.sessions.ended[s.in.ID] = endedLocalSession{company: s.company, project: s.project, cwd: s.view.Cwd, at: e.opt.Now()}
}

// localHeir returns the heir of the ended session id, or ErrSessionNotFound.
func (e *Engine) localHeir(id, from string) (*localSessionState, error) {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	ended, ok := e.sessions.ended[id]
	if !ok {
		return nil, ErrSessionNotFound
	}
	var best *localSessionState
	for sid, s := range e.sessions.all {
		if sid == from || sid == id || s.company != ended.company {
			continue
		}
		select {
		case <-s.ready:
		default:
			continue
		}
		if ended.project != "" && s.project != ended.project || ended.project == "" && (s.project != "" || s.view.Cwd != ended.cwd) {
			continue
		}
		if best == nil || inputAfter(s, best) {
			best = s
		}
	}
	if best == nil {
		return nil, ErrSessionNotFound
	}
	return best, nil
}

func inputAfter(a, b *localSessionState) bool {
	var at, bt time.Time
	if a.lastInput != nil {
		at = *a.lastInput
	}
	if b.lastInput != nil {
		bt = *b.lastInput
	}
	if !at.Equal(bt) {
		return at.After(bt)
	}
	return a.in.ID < b.in.ID
}
