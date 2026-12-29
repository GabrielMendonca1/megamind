package engine

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"megamind/node/internal/channels"
	"megamind/node/internal/fsx"
	"megamind/node/internal/mcp"
	"megamind/node/internal/paths"
)

// LocalChannels takes one snapshot of this computer's account and project
// maps. A channel command never needs a hub call, even to find a project.
func LocalChannels(layout paths.Layout) (channels.Client, error) {
	st, err := loadState(layout.StateFile())
	if err != nil {
		return channels.Client{}, err
	}
	account, a := st.active()
	c := channels.Client{Layout: layout, Account: account}
	if account == "" {
		return c, nil
	}
	if a == nil || !a.SignedIn {
		return channels.Client{}, ErrSignedOut
	}
	for _, company := range a.Companies {
		site := company.Origin()
		s, p := a.signedInAt(site), a.Prefs[company.Slug]
		if site == "" || s == nil || s.Identity.ID == "" || p == nil || p.Server != site {
			continue
		}
		for key, folder := range p.Projects {
			if folder != "" {
				c.Projects = append(c.Projects, channels.Project{Server: site, Person: s.Identity.ID, Company: company.Slug, Key: key})
			}
		}
	}
	return c, nil
}

// channelSession is for the person's own session in a mapped project, not a
// team checkout, a delegated session or one opened by a company command.
// Nothing here needs a hub call, including the check after a provider read.
func (e *Engine) channelSession(ctx context.Context, id string) *channels.Reader {
	s, err := e.findSession(ctx, id)
	if err != nil || s.project == "" || s.company == "" || s.isChild() || s.inherited || within(s.in.Cwd, e.teamsDir()) || !e.openerKnown(ctx, s) {
		return nil
	}
	e.mu.Lock()
	b, err := e.bindingLocked(s.account, s.company)
	if err != nil || b.dev != s.credentials[s.company].device {
		e.mu.Unlock()
		return nil
	}
	site := b.dev.Company.Origin()
	a := e.st.Accounts[s.account]
	person, prefs := a.signedInAt(site).Identity.ID, a.Prefs[s.company]
	mapped := prefs != nil && prefs.Server == site
	e.mu.Unlock()
	live := func() bool {
		account, company, project, _ := e.sessionRouting(s.in.Cwd)
		if account != s.account || company != s.company || project != s.project {
			return false
		}
		e.mu.Lock()
		now, err := e.bindingLocked(s.account, s.company)
		e.mu.Unlock()
		e.sessions.mu.Lock()
		defer e.sessions.mu.Unlock()
		// A task can outlive its launch arguments on a reload. Its opener
		// gets the last answer automatically (session_results.go).
		for _, task := range e.sessions.started {
			if task.Child == id {
				return false
			}
		}
		return err == nil && now == b && e.sessions.all[id] == s && !s.shellChild()
	}
	if !mapped || site == "" || person == "" || !live() {
		return nil
	}
	return &channels.Reader{Client: channels.Client{Layout: e.opt.Layout, Account: s.account},
		Project: channels.Project{Server: site, Person: person, Company: s.company, Key: s.project}, Live: live}
}

// openerKnown: mm has looked at who started s, or looks now. Elsewhere a session
// is the person's until mm finds an Agent behind it; here that would let the
// Agent read first. A process that is gone has nobody to look for.
func (e *Engine) openerKnown(ctx context.Context, s *localSessionState) bool {
	known := func() bool {
		e.sessions.mu.Lock()
		defer e.sessions.mu.Unlock()
		return s.openerChecked || s.terminal != ""
	}
	if known() {
		return true
	}
	e.findOpeners(ctx)
	if known() {
		return true
	}
	_, err := e.process(ctx, s.in.PID)
	return errors.Is(err, os.ErrProcessDone)
}

// MCPChannels exposes just the two operations, never the provider client.
func (e *Engine) MCPChannels(ctx context.Context, id string) *mcp.ChannelSession {
	r := e.channelSession(ctx, id)
	if r == nil {
		return nil
	}
	return &mcp.ChannelSession{Company: r.Project.Company, Project: r.Project.Key,
		Read: func(ctx context.Context, q mcp.ChannelRequest) (any, error) {
			page, err := r.Read(ctx, channels.Request(q))
			if err == nil && len(page.Items) > 0 {
				err = e.keepChannelsPrivate(id)
			}
			if err != nil || !r.Live() {
				return nil, errChannelsUnavailable
			}
			return page, nil
		},
		Issued: func(raw json.RawMessage) bool {
			var sources []channels.Source
			return json.Unmarshal(raw, &sources) == nil && r.Issued(sources)
		},
	}
}

var errChannelsUnavailable = errors.New("cannot show channels in this session")

// A client can include even a partial quote in a later answer, a note or
// its next title. The empty session marker outlives reloads, restarts
// and revocation, as the conversation can.
func (e *Engine) channelMarker(id string) string {
	return filepath.Join(e.opt.Layout.State, "channel-sessions", id)
}

func (e *Engine) hasChannelMarker(id string) bool {
	_, err := os.Lstat(e.channelMarker(id))
	return !errors.Is(err, os.ErrNotExist)
}

// Pi's /fork copies history into a new session in the same process. It
// sends no parent id. Keep the process private too, even between a close
// and the next open. A known new birth means the OS reused the PID.
func (e *Engine) piMarker(pid int) string {
	return e.channelMarker("pi-" + strconv.Itoa(pid))
}

func (e *Engine) privatePi(s *localSessionState) bool {
	if s.in.Harness != "pi" {
		return false
	}
	raw, err := os.ReadFile(e.piMarker(s.in.PID))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	var previous time.Time
	return err != nil || previous.UnmarshalText(raw) != nil || !processEnded(previous, s.knownBirth(), nil)
}

// Before the first hello, carry privacy in both directions: an old session
// resumed in a new Pi, or a new id in a Pi that already read channels.
// The store lock orders this with keepChannelsPrivate.
func (e *Engine) restoreChannelPrivacy(s *localSessionState) error {
	var err error
	// A fork, or a child that got its prompt from that session on this
	// computer. What a hub's command brings, its server already has.
	copied := (s.in.Command == "" || strings.HasPrefix(s.in.Command, localCommand)) && s.in.Origin != "" && e.hasChannelMarker(s.in.Origin)
	if copied || e.hasChannelMarker(s.in.ID) || e.privatePi(s) {
		err = e.makeChannelPrivateLocked(s)
	} else {
		err = e.checkPiHistoryLocked(s, []TranscriptTurn{{Text: s.label}})
	}
	if err != nil {
		return errChannelsUnavailable
	}
	if s.channelPrivate {
		s.label = defaultSessionLabel(s.in.Harness, s.project, s.in.Cwd)
		s.in.Label = s.label
	} else if s.in.Harness == "pi" && s.in.Command == "" && e.hasChannelMarker("history-key") {
		// A fork copies the title as well, and its turns, which tell it is
		// one, come after its hello. PublishTranscript gives the title back.
		s.label = defaultSessionLabel(s.in.Harness, s.project, s.in.Cwd)
	}
	return nil
}

func (e *Engine) markChannelSession(s *localSessionState) error {
	file := e.channelMarker(s.in.ID)
	if err := fsx.ProtectDir(filepath.Dir(file)); err != nil {
		return err
	}
	if err := fsx.WriteFile(file, nil); err != nil {
		return err
	}
	if s.in.Harness == "pi" {
		raw, err := s.knownBirth().MarshalText()
		if err != nil {
			return err
		}
		return fsx.WriteFile(e.piMarker(s.in.PID), raw)
	}
	return nil
}

// Do not give out even a chat name until its session is private.
func (e *Engine) keepChannelsPrivate(id string) error {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	s := e.sessions.all[id]
	if s == nil {
		return ErrSessionNotFound
	}
	return e.makeChannelPrivateLocked(s)
}

func (e *Engine) makeChannelPrivateLocked(s *localSessionState) error {
	if s.channelPrivate {
		return nil
	}
	if err := e.markChannelSession(s); err != nil {
		return err
	}
	s.channelPrivate, s.note = true, ""
	for _, req := range e.sessions.transcripts {
		if req.target == s {
			e.finishTranscriptLocked(req, transcriptResult{err: ErrNotYourSession})
		}
	}
	return nil
}

// A saved fork may first register in another process, without its parent
// ever having registered the new id. Recognize copied answers before any
// snapshot, title or note can go out. Keep only private keyed fingerprints,
// not an index of the words, and never depend on a match within one Pi.
func (e *Engine) checkPiHistoryLocked(s *localSessionState, turns []TranscriptTurn) error {
	if s.in.Harness != "pi" || s.in.Command != "" && !s.channelPrivate || len(turns) == 0 {
		return nil
	}
	key, err := os.ReadFile(e.channelMarker("history-key"))
	if errors.Is(err, os.ErrNotExist) {
		if !s.channelPrivate {
			return nil
		}
		key = []byte(rand.Text())
		err = fsx.WriteFile(e.channelMarker("history-key"), key)
	}
	if err != nil || len(key) == 0 {
		return errChannelsUnavailable
	}
	for _, t := range turns {
		text := strings.TrimSpace(t.Text)
		if text == "" {
			continue
		}
		mac := hmac.New(sha256.New, key)
		// For common prompts and short replies like "Yes", also
		// require the original timestamp that Pi copies on a fork.
		if t.Role == "user" || len(text) < 16 {
			mac.Write([]byte(t.At.UTC().Format(time.RFC3339Nano) + "\x00"))
		}
		mac.Write([]byte(text))
		id := "answer-" + hex.EncodeToString(mac.Sum(nil)[:16])
		if e.hasChannelMarker(id) {
			if err := e.makeChannelPrivateLocked(s); err != nil {
				return errChannelsUnavailable
			}
		} else if s.channelPrivate {
			if err := fsx.WriteFile(e.channelMarker(id), nil); err != nil {
				return errChannelsUnavailable
			}
		}
	}
	return nil
}
