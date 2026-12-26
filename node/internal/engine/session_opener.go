package engine

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// Who opened a session that did not come through mm.
//
// A session started by start_session or a hub names its opener (SessionOpen
// Origin and Command). Anything else used to count as the person's, also an
// Agent that another Agent started from its shell tool (a test script, a
// detached tmux): nobody sees it, and it never closed. mm now looks at how
// the session's process was started:
//
//   - one of its parents is the Agent of another session, or
//   - a process between it and its terminal carries the mark an Agent's
//     shell tool leaves in the environment of what it runs.
//
// The mark alone is not enough: a terminal app or a tmux server an Agent
// started passes it on to every shell the person opens there later. So a
// session under a terminal app is always the person's, and one under tmux is
// an Agent's only while no client ever attached to its tmux session. When mm
// cannot tell, the session stays the person's and mm never closes it.

// openerDepth bounds the walk from a session's process to its terminal.
const openerDepth = 16

// startedProcess is what mm reads of a process to tell who started it.
type startedProcess struct {
	parent int
	tty    string // "" without a controlling terminal
	path   string // the executable; some systems report only its name
	// env is the environment the process started with, as " KEY=value "
	// words. On macOS the command line comes first. Empty when the system
	// does not show it or the process overwrote it (an Agent sets its title).
	env string
}

// shellOpener is the finding for one session.
type shellOpener struct {
	agent  bool   // an Agent (or a script it ran) opened it
	origin string // that Agent's session, when known
	tmux   bool   // rests on nobody having attached to its tmux session
}

var (
	// The Agent's shell tool names its session to the commands it runs.
	piShellMark = regexp.MustCompile(` PI_SESSION_ID=([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}) `)
	// Claude Code, Codex and Gemini mark theirs too.
	otherShellMark = regexp.MustCompile(` (?:CLAUDECODE=1|GEMINI_CLI=1|CODEX_THREAD_ID=[0-9a-f-]{36}) `)
	tmuxSocket     = regexp.MustCompile(` TMUX=(/[^ ,]+),`)
)

func (p startedProcess) isTmux() bool {
	name := filepath.Base(p.path)
	return name == "tmux" || strings.HasPrefix(name, "tmux:")
}

func (p startedProcess) isApp() bool { return strings.Contains(p.path, ".app/Contents/") }

// findOpener tells who started the process pid of a session. agents maps the
// processes of the other sessions to their ids.
func (e *Engine) findOpener(ctx context.Context, pid int, agents map[int]string) (shellOpener, error) {
	read, attached := readStartedProcess, tmuxAttached
	if e.startedProcess != nil {
		read, attached = e.startedProcess, e.tmuxAttached
	}
	var found shellOpener
	tty, socket := "", ""
	pastTerminal := false
	for depth := 0; depth < openerDepth && pid > 1; depth++ {
		p, err := read(ctx, pid)
		if err != nil {
			return shellOpener{}, err
		}
		if depth == 0 {
			tty = p.tty
			// Without a terminal and without app bundles to recognize, the
			// person's editor looks like an Agent's script.
			pastTerminal = tty == "" && runtime.GOOS != "darwin"
		} else if p.isApp() {
			return shellOpener{}, nil
		} else if id := agents[pid]; id != "" {
			return shellOpener{agent: true, origin: id}, nil
		} else if !pastTerminal && tty != "" && p.tty != tty {
			// p serves the session's terminal.
			if p.isTmux() {
				if !found.agent || socket == "" {
					return shellOpener{}, nil
				}
				seen, err := attached(ctx, socket, tty)
				if err != nil || seen {
					return shellOpener{}, err
				}
				found.tmux = true
				return found, nil
			}
			// Another terminal program (screen, sshd, a pty library): the
			// person may be looking at it, so the mark proves nothing
			// without that Agent among its parents.
			if !found.agent {
				return found, nil
			}
			pastTerminal, found = true, shellOpener{}
		}
		if !pastTerminal {
			if m := piShellMark.FindStringSubmatch(p.env); m != nil {
				found.agent = true
				if found.origin == "" {
					found.origin = m[1]
				}
			} else if otherShellMark.MatchString(p.env) {
				found.agent = true
			}
			if m := tmuxSocket.FindStringSubmatch(p.env); m != nil && socket == "" {
				socket = m[1]
			}
		}
		pid = p.parent
	}
	return found, nil
}

// tmuxAttached reports whether a client is or ever was attached to the tmux
// session that shows the terminal tty.
func tmuxAttached(ctx context.Context, socket, tty string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tmux", "-S", socket, "list-panes", "-a", "-F", "#{pane_tty} #{session_attached} #{session_last_attached}").Output()
	if err != nil {
		return false, err
	}
	shown := false
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) < 2 || strings.TrimPrefix(f[0], "/dev/") != tty {
			continue
		}
		shown = true
		if f[1] != "0" || (len(f) > 2 && f[2] != "0") {
			return true, nil
		}
	}
	if !shown {
		return false, errors.New("tmux does not list the terminal " + tty)
	}
	return false, nil
}

// findOpeners looks once at each session that names no opener and has no
// Desk terminal. A failed look is repeated by the next sweep.
func (e *Engine) findOpeners(ctx context.Context) {
	var todo []*localSessionState
	e.sessions.mu.Lock()
	for _, s := range e.readyLocked() {
		if !s.openerChecked && !s.isChild() && s.terminal == "" {
			todo = append(todo, s)
		}
	}
	e.sessions.mu.Unlock()
	for _, s := range todo {
		opener, err := e.findOpener(ctx, s.in.PID, e.otherAgents(s))
		if err != nil {
			continue
		}
		e.sessions.mu.Lock()
		if !s.openerChecked { // two looks may run at once: the first decides
			s.openerChecked, s.opener = true, opener
		}
		e.sessions.mu.Unlock()
	}
}

// otherAgents maps the processes of the sessions other than s to their ids.
func (e *Engine) otherAgents(s *localSessionState) map[int]string {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	out := map[int]string{}
	for id, o := range e.sessions.all {
		if o.in.PID != s.in.PID {
			out[o.in.PID] = id
		}
	}
	return out
}

// stillUnseen checks again, right before mm closes s on its own, that nobody
// attached to its tmux session since mm looked.
func (e *Engine) stillUnseen(ctx context.Context, s *localSessionState) bool {
	e.sessions.mu.Lock()
	tmux := s.opener.tmux
	e.sessions.mu.Unlock()
	if !tmux {
		return true
	}
	opener, err := e.findOpener(ctx, s.in.PID, e.otherAgents(s))
	return err == nil && opener.agent
}

// inheritedLaunch reports that in carries the open command of another live
// session: an Agent mm started passes its environment on to the Agents it
// runs, which then announce themselves with its command and origin. Only the
// older process is the one mm started. Store lock held.
func (e *Engine) inheritedLaunchLocked(in SessionOpen, birth time.Time) bool {
	if in.Command == "" || birth.IsZero() {
		return false
	}
	for id, o := range e.sessions.all {
		if id != in.ID && o.in.Command == in.Command && o.in.PID != in.PID && !o.birth.IsZero() && !o.birth.After(birth) {
			return true
		}
	}
	return false
}
