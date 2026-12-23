package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"
)

// Owner close: the session's owner (the Desktop's close, a personal agent through a
// company hub or the personal area) asks mm to end one of their sessions.
// It closes for real, whoever opened the session and wherever it runs:
//
//  1. a Desktop that runs device commands closes its tab;
//  2. a Desk (herdr-core) terminal or a headless Agent mm started ends as
//     the person's close does (closeAgent, resumable);
//  3. any other terminal: mm ends the Agent process itself (SIGTERM to that
//     one process, only while its pid still has the session's birth).
//
// The Agent's history stays on disk (`pi --session <id>`).

// ownerCloseWait bounds how long an Agent may take to exit after SIGTERM.
var ownerCloseWait = 5 * time.Second

// errOwnerCloseUnsupported: this system cannot end a foreign process.
var errOwnerCloseUnsupported = errors.New("closing a session in another terminal is not supported on this system")

// ownerClose ends s and reports how ("desktop", "desk", "process").
// askDesktop is false when the Desktop was already offered this close.
func (e *Engine) ownerClose(ctx context.Context, s *localSessionState, cause string, askDesktop bool) (string, error) {
	if askDesktop {
		args, _ := json.Marshal(CloseArgs{SessionID: s.in.ID, PID: s.in.PID, PIDBirth: s.knownBirth()})
		event := DeviceCommandEvent{ID: "owner-close-" + randomHex(8), Kind: "close", Account: s.account, Args: args, Env: map[string]string{}, ExpiresAt: e.opt.Now().Add(20 * time.Second)}
		if res, ok := e.runners.offer(ctx, event.ID, "device_command", "close", event, 20*time.Second); ok && res.OK {
			e.logf("mm: session %s closed by the Desktop (%s)", s.in.ID, cause)
			e.removeSession(ctx, s)
			return "desktop", nil
		}
	}
	e.resolveTerminals(ctx, true)
	e.classifySessions(ctx, true)
	if err := e.closeAgent(ctx, s, "closed"); err == nil {
		e.logf("mm: session %s closed (%s)", s.in.ID, cause)
		return "desk", nil
	} else if !errors.Is(err, ErrNotClosable) {
		return "", err
	}
	if err := e.terminateSession(ctx, s); err != nil {
		return "", err
	}
	e.logf("mm: session %s ended by signal (%s)", s.in.ID, cause)
	e.recordClosed(s, "closed")
	e.removeSession(ctx, s)
	return "process", nil
}

// terminateSession sends SIGTERM to the session's own process, never to
// another one: the pid must still carry the birth the session registered
// with. It waits for the process to exit.
func (e *Engine) terminateSession(ctx context.Context, s *localSessionState) error {
	birth := s.knownBirth()
	pid := s.in.PID
	if pid <= 1 || birth.IsZero() || pid == os.Getpid() {
		return ErrNotClosable
	}
	check := func() (bool, error) {
		at, err := e.sessionProcessBirth(ctx, pid)
		if errors.Is(err, os.ErrProcessDone) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if !at.Equal(birth) {
			return true, nil // another process has the pid now: the session's is gone
		}
		return false, nil
	}
	gone, err := check()
	if err != nil {
		return ErrNotClosable
	}
	if gone {
		return nil
	}
	if err := terminateProcess(pid); err != nil {
		if errors.Is(err, errOwnerCloseUnsupported) {
			return ErrNotClosable
		}
		return err
	}
	deadline := time.Now().Add(ownerCloseWait)
	for time.Now().Before(deadline) {
		if gone, err := check(); err == nil && gone {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return errors.New("the Agent did not exit after SIGTERM")
}

// recordClosed keeps a closed session resumable in recently_closed, as
// closeAgent does.
func (e *Engine) recordClosed(s *localSessionState, reason string) ClosedSession {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	closed := ClosedSession{ID: s.in.ID, Label: s.view.Label, Cwd: s.in.Cwd, Origin: s.view.Origin, Reason: reason, ClosedAt: e.opt.Now().UTC(), Resume: resumeArgv(s)}
	e.sessions.closed = append([]ClosedSession{closed}, e.sessions.closed...)
	if len(e.sessions.closed) > 32 {
		e.sessions.closed = e.sessions.closed[:32]
	}
	return closed
}
