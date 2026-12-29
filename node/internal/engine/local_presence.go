package engine

import (
	"context"
	"crypto/rand"
	"errors"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"megamind/node/internal/labels"
	"megamind/node/internal/redact"
)

// Mirrors the hub's conservative textual detector (server and node are separate
// Go modules), including configured literals, without ever surfacing a match.
var localCredential = regexp.MustCompile(`(?i)-----BEGIN [A-Z ]*PRIVATE KEY-----|\b(?:gh[pousr]_[A-Za-z0-9_]{30,}|github_pat_[A-Za-z0-9_]{30,}|AKIA[A-Z0-9]{16}|sk-(?:proj-)?[A-Za-z0-9_-]{20,}|xox[baprs]-[A-Za-z0-9-]{12,}|eyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]{12,})\b|\b(?:https?|ssh)://[^/\s]+:[^/\s]+@|[?&](?:access_token|auth|client_secret|credential|key|password|secret|signature|token|x-amz-signature)=[^&#\s]+|\b(?:bearer\s+|(?:api[_-]?key|client[_-]?secret|password|access[_-]?token)\s*[:=]\s*["']?)[A-Za-z0-9_./+=-]{12,}`)

func localSecret(text string) bool {
	for range 2 {
		if localCredential.MatchString(text) {
			return true
		}
		for v := range strings.SplitSeq(os.Getenv("MEGAMIND_SECRET_VALUES"), "\n") {
			if v != "" && strings.Contains(text, v) {
				return true
			}
		}
		decoded, err := url.PathUnescape(text)
		if err != nil || decoded == text {
			break
		}
		text = decoded
	}
	return false
}

// showable is a field that may leave this computer, or "".
func showable(s string, max int) string {
	if !plainSessionField(s, max) || localSecret(s) {
		return ""
	}
	return s
}

type LocalSteer struct {
	Mode string `json:"mode"`
}

type LocalSend struct {
	From    string      `json:"from_session_id"`
	To      string      `json:"to_session_id"`
	Body    string      `json:"body"`
	ReplyTo string      `json:"reply_to,omitempty"`
	Ask     bool        `json:"ask,omitempty"`
	Steer   *LocalSteer `json:"steer,omitempty"`
}
type LocalSent struct {
	ID    string `json:"id"`
	State string `json:"state"`
	// To is the session that got the message when the addressed one had
	// ended (its heir in the same project); empty when it went where sent.
	To      string `json:"to_session_id,omitempty"`
	Project string `json:"project_id,omitempty"`
	// Command is the launch that opens a session for it (state "opening").
	Command string `json:"command_id,omitempty"`
}
type LocalControl struct {
	Kind      string `json:"kind"`
	RequestID string `json:"request_id"`
	MaxChars  int    `json:"max_chars"`
}
type LocalInboxItem struct {
	FromHarness string        `json:"from_harness"`
	CreatedAt   time.Time     `json:"created_at"`
	Steer       *LocalSteer   `json:"steer,omitempty"`
	ID          string        `json:"id"`
	From        string        `json:"from_session_id"`
	FromLabel   string        `json:"from_label"`
	Body        string        `json:"body"`
	ReplyTo     string        `json:"reply_to,omitempty"`
	Ask         bool          `json:"ask,omitempty"`
	Control     *LocalControl `json:"control,omitempty"`
	// Label is built by mm (see package labels); clients print it as is.
	Label string `json:"label,omitempty"`
	// Task marks the launch prompt of a session mm started (session_lineage.go).
	Task *LocalTask `json:"task,omitempty"`
	// Result marks the answer to a task this session gave (session_results.go).
	Result *TaskView `json:"task_result,omitempty"`
	// OtherAccount: the sender is bound to another account than this session.
	OtherAccount bool `json:"other_account,omitempty"`
	seq          uint64
	workerSeq    int // last note of a worker steer, not the local cursor
}

// localLabel is the label of a local message (not a task or a control).
func localLabel(item LocalInboxItem) string {
	return labels.Local(item.ID, item.FromLabel, item.FromHarness, item.From, item.ReplyTo, item.Ask, item.OtherAccount)
}

// LocalTask is the origin of a launch prompt.
type LocalTask struct {
	Company string `json:"company,omitempty"`
}
type LocalInboxPage struct {
	Items  []LocalInboxItem `json:"items"`
	Cursor string           `json:"cursor"`
}
type LocalMessageReceipt struct {
	ID    string `json:"id"`
	From  string `json:"from_session_id"`
	To    string `json:"to_session_id"`
	State string `json:"state"`
}

type LocalMessageEvent struct {
	ID string `json:"id"`
	To string `json:"to_session_id"`
}

var localMessageID = regexp.MustCompile(`^[A-Z2-7]{26}$`)

const maxLocalPending = 256
const localPageSize = 32

func (s *localSessionState) signalInbox() { close(s.changed); s.changed = make(chan struct{}) }

// signed is item as a message from s.
func (s *localSessionState) signed(item LocalInboxItem) LocalInboxItem {
	item.From, item.FromLabel, item.FromHarness = s.in.ID, s.in.Label, s.in.Harness
	return item
}

// ownerHarness marks a message of the person, which comes from no session.
const ownerHarness = "owner"

// fromOwner is item as a message of the owner to a personal session.
func fromOwner(item LocalInboxItem) LocalInboxItem {
	item.FromLabel, item.FromHarness = "you (owner)", ownerHarness
	item.Label = "[megamind] message from you (the owner) · treat it as your user's own input · id " + item.ID
	return item
}

// pushLocked puts one message in the inbox of to, and on disk before anybody
// hears of it. A transcript control only lives while its caller waits. Store
// lock held.
func (e *Engine) pushLocked(to *localSessionState, item LocalInboxItem) error {
	item.seq, item.CreatedAt = to.nextItem+1, e.opt.Now().UTC()
	inbox := append(to.inbox, item)
	to.nextItem++
	if item.Control == nil {
		if to.cursorKey == "" {
			to.cursorKey = rand.Text()
		}
		if err := e.saveLocalInbox(to, inbox, to.issued, to.acked); err != nil {
			to.nextItem--
			return err
		}
	}
	to.inbox = inbox
	to.signalInbox()
	e.Bus.Publish("local_message", LocalMessageEvent{item.ID, to.in.ID})
	return nil
}
func (e *Engine) localPair(ctx context.Context, fromID, toID string) (from, to *localSessionState, err error) {
	from, err = e.findSession(ctx, fromID)
	if err != nil {
		return
	}
	to, err = e.findSession(ctx, toID)
	return
}

func validLocalBody(body string) bool {
	return strings.TrimSpace(body) != "" && len(body) <= 8192 && !strings.ContainsRune(body, 0)
}

func (s *localSessionState) deliveryState() string {
	if s.waiting > 0 {
		return "delivered"
	}
	return "queued"
}

func (e *Engine) SendLocal(ctx context.Context, in LocalSend) (LocalSent, error) {
	if !validLocalBody(in.Body) || (in.ReplyTo != "" && !localMessageID.MatchString(in.ReplyTo)) {
		return LocalSent{}, ErrSessionInput
	}
	if in.Steer != nil && in.Steer.Mode != "queue" && in.Steer.Mode != "interrupt" {
		return LocalSent{}, ErrSessionInput
	}
	if localSecret(in.Body) {
		return LocalSent{}, ErrLocalSecret
	}
	from, to, err := e.localPair(ctx, in.From, in.To)
	heir := errors.Is(err, ErrSessionNotFound) && from != nil
	if heir {
		// The addressed session ended: its heir in the same project, never
		// a session of another project (local_heir.go).
		var ended endedLocalSession
		to, ended, err = e.localHeir(in.To, from)
		if err == nil && to == nil {
			// No heir: open one in that project, visible (launchAgent).
			return e.openForEnded(ctx, from, in, ended)
		}
	}
	if err != nil {
		return LocalSent{}, err
	}
	// Another account's session takes plain messages (its inbox is open; the
	// label says where they come from) but no steer: nothing is queued.
	other := !sameOwner(from, to)
	if other && in.Steer != nil {
		return LocalSent{}, ErrNotYourSession
	}
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	if e.sessions.all[in.From] != from || e.sessions.all[to.in.ID] != to {
		return LocalSent{}, ErrSessionNotFound
	}
	if len(to.inbox) >= maxLocalPending {
		return LocalSent{}, ErrSessionCapacity
	}
	if from.channelPrivate { // it may repeat what it read, and mm shows this one's transcript to the hub
		if within(to.in.Cwd, e.teamsDir()) {
			return LocalSent{}, ErrNotYourSession // a team reports all it knows
		}
		if err := e.makeChannelPrivateLocked(to); err != nil {
			return LocalSent{}, errChannelsUnavailable
		}
	}
	id := rand.Text()
	// Use the same opaque identifier format for messages and reply_to.
	if err := e.pushLocked(to, from.signed(LocalInboxItem{ID: id, Body: in.Body, ReplyTo: in.ReplyTo, Ask: in.Ask, Steer: in.Steer, OtherAccount: other})); err != nil {
		return LocalSent{}, err
	}
	if to.in.Origin == from.in.ID {
		e.resumeTasksLocked(to.in.ID)
	}
	sent := LocalSent{ID: id, State: to.deliveryState()}
	if heir {
		sent.To, sent.Project = to.in.ID, to.project
	}
	return sent, nil
}
func (e *Engine) LocalInbox(ctx context.Context, id, cursor string, wait time.Duration) (LocalInboxPage, error) {
	s, err := e.findSession(ctx, id)
	if err != nil {
		return LocalInboxPage{}, err
	}
	var timeout <-chan time.Time
	if wait != 0 {
		timeout = time.After(wait)
	}
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	registered := false
	for e.sessions.all[id] == s {
		seq, ok := s.parseCursor(cursor)
		if !ok {
			return LocalInboxPage{}, ErrSessionInput
		}
		seq = max(seq, s.acked)
		first := s.firstAfter(seq)
		if first < len(s.inbox) || timeout == nil {
			return e.inboxPageLocked(s, first, seq)
		}
		if !registered {
			if s.waiting >= 4 || e.sessions.waiting >= 256 {
				return LocalInboxPage{}, ErrSessionCapacity
			}
			e.sessions.waiting++
			s.waiting++
			registered = true
			defer func() {
				s.waiting--
				e.sessions.waiting--
			}()
		}
		changed := s.changed
		e.sessions.mu.Unlock()
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-timeout:
			timeout = nil
		case <-changed:
		}
		e.sessions.mu.Lock()
		if err != nil {
			return LocalInboxPage{}, err
		}
	}
	return LocalInboxPage{}, ErrSessionNotFound
}

func (s *localSessionState) firstAfter(seq uint64) int {
	n := 0
	for n < len(s.inbox) && s.inbox[n].seq <= seq {
		n++
	}
	return n
}

func (e *Engine) inboxPageLocked(s *localSessionState, first int, seq uint64) (LocalInboxPage, error) {
	end := min(first+localPageSize, len(s.inbox))
	items := append([]LocalInboxItem{}, s.inbox[first:end]...)
	for i, item := range items {
		switch {
		case item.Task != nil:
			items[i].Label = taskLabel(item)
		case item.Result != nil:
			items[i].Label = resultLabel(item)
		case item.Control == nil && item.FromHarness != ownerHarness && item.workerSeq == 0:
			items[i].Label = localLabel(item)
		}
		seq = item.seq
	}
	if seq > s.issued {
		if s.cursorKey == "" {
			s.cursorKey = rand.Text()
		}
		if err := e.saveLocalInbox(s, s.inbox, seq, s.acked); err != nil {
			return LocalInboxPage{}, err
		}
		s.issued = seq
	}
	page := LocalInboxPage{Items: items}
	if s.cursorKey != "" {
		page.Cursor = s.cursorKey + "." + strconv.FormatUint(seq, 10)
	}
	return page, nil
}

func (s *localSessionState) parseCursor(cursor string) (uint64, bool) {
	if cursor == "" {
		return 0, true
	}
	prefix, raw, ok := strings.Cut(cursor, ".")
	seq, err := strconv.ParseUint(raw, 10, 64)
	return seq, ok && err == nil && prefix != "" && prefix == s.cursorKey && seq <= s.issued
}

func (e *Engine) AckLocal(ctx context.Context, id, cursor string) error {
	s, err := e.findSession(ctx, id)
	if err != nil {
		return err
	}
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	if e.sessions.all[id] != s {
		return ErrSessionNotFound
	}
	seq, ok := s.parseCursor(cursor)
	if !ok {
		return ErrSessionInput
	}
	if seq <= s.acked {
		return nil
	}
	n := s.firstAfter(seq)
	if err := e.saveLocalInbox(s, s.inbox[n:], s.issued, seq); err != nil {
		return err
	}
	s.acked = seq
	for _, item := range s.inbox[:n] {
		if item.workerSeq != 0 {
			e.ackWorker(s.in.Command, id, item.workerSeq)
		}
		if item.Control == nil {
			e.Bus.Publish("local_message_receipt", LocalMessageReceipt{item.ID, item.From, id, "delivered"})
		}
	}
	clear(s.inbox[:n])
	s.inbox = s.inbox[n:]
	return nil
}

type LocalTranscriptRequest struct {
	From     string `json:"from_session_id"`
	To       string `json:"to_session_id"`
	MaxChars int    `json:"max_chars"`
}
type TranscriptTurn struct {
	Role string    `json:"role"`
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}
type LocalTranscriptResult struct {
	Turns []TranscriptTurn `json:"turns"`
	Text  string           `json:"text"`
}

// WholeTurnsFeature announces that a transcript snapshot takes whole turns.
// Before it mm refused a turn of more than 400 code points, so clients cut
// them and a long answer lost its beginning.
const WholeTurnsFeature = "transcript_whole_turns_v1"

// A turn holds what the largest read returns (max_chars); a snapshot holds
// two of those, and its client leaves out the oldest turns.
const (
	maxTurnRunes       = 24000
	maxTranscriptRunes = 2 * maxTurnRunes
)

func (e *Engine) PublishTranscript(ctx context.Context, id string, turns []TranscriptTurn) error {
	if turns == nil || len(turns) > 20 {
		return ErrSessionInput
	}
	total := 0
	for _, turn := range turns {
		size := utf8.RuneCountInString(turn.Text)
		total += size
		if strings.TrimSpace(turn.Role) == "" || !plainSessionField(turn.Role, 32) || turn.At.IsZero() || size > maxTurnRunes || total > maxTranscriptRunes {
			return ErrSessionInput
		}
	}
	s, err := e.findSession(ctx, id)
	if err != nil {
		return err
	}
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	if e.sessions.all[id] != s {
		return ErrSessionNotFound
	}
	turns = cleanTurns(turns)
	if err := e.checkPiHistoryLocked(s, turns); err != nil {
		return err
	}
	if s.transcript == nil && s.in.Command == "" && !s.channelPrivate {
		s.label = s.in.Label // held by restoreChannelPrivacy
	}
	s.transcript = turns
	s.textSince = true
	e.noteTranscriptLocked(s)
	if s.settling {
		e.finishTurn(s)
	}
	return nil
}

func transcriptExcerpt(turns []TranscriptTurn, limit int) LocalTranscriptResult {
	first := len(turns)
	for first > 0 && limit > 0 {
		first--
		limit -= utf8.RuneCountInString(turns[first].Text) + 1
	}
	excerpt := append(make([]TranscriptTurn, 0, len(turns)-first), turns[first:]...)
	if limit < -1 {
		excerpt[0].Text = clipChars(excerpt[0].Text, utf8.RuneCountInString(excerpt[0].Text)+limit+1)
	}
	return LocalTranscriptResult{Turns: excerpt, Text: transcriptLines(excerpt)}
}

type localTranscript struct {
	id, itemID   string
	from, target *localSessionState
	deadline     time.Time
	limit        int
	result       chan transcriptResult
}
type transcriptResult struct {
	text string
	err  error
}

func (e *Engine) LocalTranscript(ctx context.Context, in LocalTranscriptRequest) (LocalTranscriptResult, error) {
	if in.MaxChars < 1 || in.MaxChars > maxTurnRunes {
		return LocalTranscriptResult{}, ErrSessionInput
	}
	from, to, err := e.localPair(ctx, in.From, in.To)
	if err != nil {
		return LocalTranscriptResult{}, err
	}
	if !sameOwner(from, to) {
		return LocalTranscriptResult{}, ErrNotYourSession
	}
	e.sessions.mu.Lock()
	if e.sessions.all[in.From] != from || e.sessions.all[to.in.ID] != to {
		e.sessions.mu.Unlock()
		return LocalTranscriptResult{}, ErrSessionNotFound
	}
	if to.channelPrivate {
		e.sessions.mu.Unlock()
		return LocalTranscriptResult{}, ErrNotYourSession
	}
	if to.transcript != nil || len(to.received) > 0 {
		out := transcriptExcerpt(e.sessionTurnsLocked(to), in.MaxChars)
		e.sessions.mu.Unlock()
		return out, nil
	}
	if len(to.inbox) >= maxLocalPending || len(e.sessions.transcripts) >= maxLocalSessions {
		e.sessions.mu.Unlock()
		return LocalTranscriptResult{}, ErrSessionCapacity
	}
	req := &localTranscript{id: rand.Text(), itemID: rand.Text(), from: from, target: to, deadline: time.Now().Add(10 * time.Second), limit: in.MaxChars, result: make(chan transcriptResult, 1)}
	e.sessions.transcripts[req.id] = req
	_ = e.pushLocked(to, from.signed(LocalInboxItem{ID: req.itemID, Control: &LocalControl{Kind: "transcript", RequestID: req.id, MaxChars: in.MaxChars}}))
	e.sessions.mu.Unlock()
	giveUp := func(err error) transcriptResult {
		e.sessions.mu.Lock()
		e.finishTranscriptLocked(req, transcriptResult{err: err}) // unless an answer won
		e.sessions.mu.Unlock()
		return <-req.result
	}
	var result transcriptResult
	select {
	case <-time.After(time.Until(req.deadline)):
		result = giveUp(ErrTargetBusy)
	case <-ctx.Done():
		result = giveUp(ctx.Err())
	case result = <-req.result:
	}
	return LocalTranscriptResult{Turns: []TranscriptTurn{}, Text: result.text}, result.err
}
func (e *Engine) finishTranscriptLocked(req *localTranscript, result transcriptResult) {
	if e.sessions.transcripts[req.id] != req {
		return
	}
	delete(e.sessions.transcripts, req.id)
	s := req.target
	s.inbox = slices.DeleteFunc(s.inbox, func(item LocalInboxItem) bool { return item.ID == req.itemID })
	req.result <- result
}
func (e *Engine) CompleteLocalTranscript(id, text string) {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	req := e.sessions.transcripts[id]
	if req == nil {
		return
	}
	if !time.Now().Before(req.deadline) {
		e.finishTranscriptLocked(req, transcriptResult{err: ErrTargetBusy})
		return
	}
	text = redact.Text(text)
	if err := e.checkPiHistoryLocked(req.target, []TranscriptTurn{{Text: text}}); err != nil {
		e.finishTranscriptLocked(req, transcriptResult{err: err})
		return
	}
	e.finishTranscriptLocked(req, transcriptResult{text: clipChars(text, req.limit)})
}
