package account

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/henrygd/beszel/internal/redact"
)

// Personal area: the sessions of an account's computers that belong to no
// company. It is a category of its own, isolated per account: only the
// account's own mm and the personal agents it approved (agents_personal.go)
// can list or control them. No company sees it.
//
// mm reports a snapshot per computer (device) and takes commands from a
// queue; the owner's clients queue commands (read, send, start, stop) and
// wait for the result. The site stores no conversation: a read result lives
// only until it is fetched or expires.

const (
	personalOnline      = 150 // seconds since the last report
	personalWaitMax     = 25 * time.Second
	personalQueueTTL    = 120 // seconds a command waits to be taken
	personalRunTTL      = 300 // seconds a taken command may run
	personalKeepResult  = 600 // seconds a result is kept for its requester
	personalMaxSessions = 256
	personalMaxDevices  = 16
	personalMaxQueued   = 32
	personalMaxArgs     = 16 << 10
	personalMaxResult   = 1 << 20
	personalDeviceAge   = 30 * 24 * 3600
)

var (
	personalDeviceID  = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
	personalSessionID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	personalWord      = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
	personalKinds     = map[string]bool{"read": true, "send": true, "start": true, "stop": true, "spaces": true, "space": true}
	// Kinds for the computer rather than one session: a new session, and the
	// spaces of the computer's Megamind Desktop.
	personalDeviceKinds = map[string]bool{"start": true, "spaces": true, "space": true}
)

// personalWaiters bounds long polls; they hold no request slot.
var personalWaiters = make(chan struct{}, 128)

type personalBus struct {
	mu      sync.Mutex
	waiters map[string][]chan struct{}
}

var bus = &personalBus{waiters: map[string][]chan struct{}{}}

func (b *personalBus) listen(key string) (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	b.mu.Lock()
	b.waiters[key] = append(b.waiters[key], ch)
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.waiters[key] = slices.DeleteFunc(b.waiters[key], func(c chan struct{}) bool { return c == ch })
		if len(b.waiters[key]) == 0 {
			delete(b.waiters, key)
		}
	}
}

func (b *personalBus) wake(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.waiters[key] {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

func deviceKey(account, device string) string { return "device\x00" + account + "\x00" + device }
func commandKey(id string) string             { return "command\x00" + id }

type personalSession struct {
	Device   string `json:"device"`
	ID       string `json:"session_id"`
	Harness  string `json:"harness"`
	Label    string `json:"label"`
	Cwd      string `json:"cwd"`
	Branch   string `json:"branch,omitempty"`
	State    string `json:"state"`
	Busy     bool   `json:"busy"`
	Note     string `json:"note,omitempty"`
	Origin   string `json:"origin_session_id,omitempty"`
	LastSeen string `json:"last_seen"`
}

type personalDevice struct {
	ID     string `json:"device"`
	Label  string `json:"label"`
	Online bool   `json:"online"`
	SeenAt string `json:"seen_at"`
}

type personalCommand struct {
	ID      string          `json:"id"`
	Kind    string          `json:"kind"`
	Device  string          `json:"device"`
	Session string          `json:"session_id,omitempty"`
	Args    json.RawMessage `json:"args,omitempty"`
	State   string          `json:"state"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   string          `json:"error,omitempty"`
}

func plainField(v string, max int) bool {
	if !utf8.ValidString(v) || utf8.RuneCountInString(v) > max {
		return false
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func waitParam(r *http.Request) time.Duration {
	n, err := strconv.Atoi(r.URL.Query().Get("wait"))
	if err != nil || n <= 0 {
		return 0
	}
	return min(time.Duration(n)*time.Second, personalWaitMax)
}

// await blocks until key is woken, the wait ends or the client leaves. The
// caller holds no request slot or transaction.
func await(ctx context.Context, key string, wait time.Duration, ready func() bool) {
	if wait <= 0 || ready() {
		return
	}
	select {
	case personalWaiters <- struct{}{}:
		defer func() { <-personalWaiters }()
	default:
		return
	}
	ch, stop := bus.listen(key)
	defer stop()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for !ready() {
		select {
		case <-ch:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (s *Server) personalRoutes(m *http.ServeMux) {
	// Computer side (mm): snapshot and command queue.
	m.HandleFunc("PUT /api/me/personal/devices/{device}", s.personalReport)
	m.HandleFunc("DELETE /api/me/personal/devices/{device}", s.personalForget)
	m.HandleFunc("GET /api/me/personal/devices/{device}/commands", s.personalTake)
	m.HandleFunc("POST /api/me/personal/commands/{id}/result", s.personalResult)
	// Owner side (mm, Desktop): list and control.
	m.HandleFunc("GET /api/me/personal", s.personalList)
	m.HandleFunc("POST /api/me/personal/commands", s.personalQueue)
	m.HandleFunc("GET /api/me/personal/commands/{id}", s.personalShow)
}

// personalPath reports routes that manage their own request slot because
// they may wait.
func personalPath(path string) bool { return strings.HasPrefix(path, "/api/me/personal") }

func (s *Server) personalReport(w http.ResponseWriter, r *http.Request) {
	defer admit(s.requestSlots)()
	p := s.bearer(r)
	device := r.PathValue("device")
	var in struct {
		Label    string            `json:"label"`
		Sessions []personalSession `json:"sessions"`
	}
	decode(r, &in)
	in.Label = strings.TrimSpace(in.Label)
	if !personalDeviceID.MatchString(device) || in.Label == "" || !plainField(in.Label, 80) || len(in.Sessions) > personalMaxSessions {
		fail(400, "invalid_request", "Invalid personal report")
	}
	for i := range in.Sessions {
		v := &in.Sessions[i]
		v.ID, v.Origin = strings.ToLower(v.ID), strings.ToLower(v.Origin)
		if !personalSessionID.MatchString(v.ID) || (v.Origin != "" && !personalSessionID.MatchString(v.Origin)) || !personalWord.MatchString(v.Harness) || !personalWord.MatchString(v.State) ||
			!plainField(v.Label, 80) || !plainField(v.Cwd, 1024) || !plainField(v.Branch, 200) || !plainField(v.Note, 280) {
			fail(400, "invalid_request", "Invalid personal session")
		}
		v.Note = redact.Text(v.Note)
	}
	now := s.unix()
	changed := false
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		var seen int64
		wasOnline := scan(tx.QueryRow(`SELECT seen_at FROM personal_devices WHERE account=? AND device=?`, p.ID, device), &seen) && now-seen <= personalOnline
		before := personalSnapshotOf(tx, p.ID, device)
		exec(tx, `DELETE FROM personal_devices WHERE account=? AND seen_at<?`, p.ID, now-personalDeviceAge)
		if count(tx, `SELECT count(*) FROM personal_devices WHERE account=? AND device<>?`, p.ID, device) >= personalMaxDevices {
			exec(tx, `DELETE FROM personal_devices WHERE account=? AND device=(SELECT device FROM personal_devices WHERE account=? AND device<>? ORDER BY seen_at,device LIMIT 1)`, p.ID, p.ID, device)
		}
		exec(tx, `INSERT INTO personal_devices(account,device,label,seen_at) VALUES(?,?,?,?) ON CONFLICT(account,device) DO UPDATE SET label=excluded.label,seen_at=excluded.seen_at`, p.ID, device, in.Label, now)
		exec(tx, `DELETE FROM personal_sessions WHERE account=? AND device=?`, p.ID, device)
		after := make(map[string]personalSnap, len(in.Sessions))
		for _, v := range in.Sessions {
			// A session id belongs to one computer; the latest report wins.
			after[v.ID] = personalSnap{v.Harness, v.Label, v.Busy}
			exec(tx, `INSERT INTO personal_sessions(account,device,session,harness,label,cwd,branch,state,busy,note,origin,last_seen) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
				ON CONFLICT(account,session) DO UPDATE SET device=excluded.device,harness=excluded.harness,label=excluded.label,cwd=excluded.cwd,branch=excluded.branch,state=excluded.state,busy=excluded.busy,note=excluded.note,origin=excluded.origin,last_seen=excluded.last_seen`,
				p.ID, device, v.ID, v.Harness, v.Label, v.Cwd, v.Branch, v.State, v.Busy, v.Note, v.Origin, now)
		}
		changed = s.personalReportEvents(tx, p.ID, device, in.Label, before, after, wasOnline)
		s.personalPruneEvents(tx)
	})
	if changed {
		bus.wake(eventsKey(p.ID))
	}
	respond(w, 200, map[string]any{"ok": true, "online_seconds": personalOnline})
}

func (s *Server) personalForget(w http.ResponseWriter, r *http.Request) {
	defer admit(s.requestSlots)()
	p := s.bearer(r)
	device := r.PathValue("device")
	if !personalDeviceID.MatchString(device) {
		fail(400, "invalid_request", "Invalid device")
	}
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		exec(tx, `DELETE FROM personal_commands WHERE account=? AND device=?`, p.ID, device)
		exec(tx, `DELETE FROM personal_devices WHERE account=? AND device=?`, p.ID, device)
	})
	w.WriteHeader(204)
}

func (s *Server) personalExpire(tx *sql.Tx, now int64) {
	exec(tx, `UPDATE personal_commands SET state='expired',done_at=? WHERE state IN ('queued','taken') AND expires_at<=?`, now, now)
	exec(tx, `DELETE FROM personal_commands WHERE state IN ('done','failed','expired') AND done_at<=?`, now-personalKeepResult)
}

func (s *Server) personalTake(w http.ResponseWriter, r *http.Request) {
	p := func() account { defer admit(s.requestSlots)(); return s.bearer(r) }()
	device := r.PathValue("device")
	if !personalDeviceID.MatchString(device) {
		fail(400, "invalid_request", "Invalid device")
	}
	pending := func() bool {
		return count(s.readDB, `SELECT EXISTS(SELECT 1 FROM personal_commands WHERE account=? AND device=? AND state='queued' AND expires_at>?)`, p.ID, device, s.unix()) == 1
	}
	await(r.Context(), deviceKey(p.ID, device), waitParam(r), pending)
	out := []personalCommand{}
	func() {
		defer admit(s.requestSlots)()
		now := s.unix()
		s.writeRequest(r.Context(), func(tx *sql.Tx) {
			s.personalExpire(tx, now)
			// The poll is the computer being alive.
			exec(tx, `UPDATE personal_devices SET seen_at=? WHERE account=? AND device=?`, now, p.ID, device)
			rows(tx, func(rs *sql.Rows) {
				var c personalCommand
				var args string
				must(rs.Scan(&c.ID, &c.Kind, &c.Session, &args))
				c.Args, c.Device, c.State = json.RawMessage(args), device, "taken"
				out = append(out, c)
			}, `SELECT id,kind,session,args FROM personal_commands WHERE account=? AND device=? AND state='queued' ORDER BY created_at,rowid LIMIT 8`, p.ID, device)
			for _, c := range out {
				exec(tx, `UPDATE personal_commands SET state='taken',expires_at=? WHERE id=?`, now+personalRunTTL, c.ID)
			}
		})
	}()
	for _, c := range out {
		bus.wake(commandKey(c.ID))
	}
	respond(w, 200, map[string]any{"commands": out})
}

func (s *Server) personalResult(w http.ResponseWriter, r *http.Request) {
	defer admit(s.requestSlots)()
	p := s.bearer(r)
	id := r.PathValue("id")
	var in struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	decode(r, &in)
	if !tokenChars.MatchString(id) || len(in.Result) > personalMaxResult || !plainField(in.Error, 500) {
		fail(400, "invalid_request", "Invalid command result")
	}
	state := "done"
	if !in.OK {
		state = "failed"
	}
	if len(in.Result) == 0 {
		in.Result = json.RawMessage("null")
	}
	in.Result = cleanJSON(in.Result)
	now := s.unix()
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		if exec(tx, `UPDATE personal_commands SET state=?,result=?,error=?,done_at=? WHERE id=? AND account=? AND state='taken'`, state, string(in.Result), in.Error, now, id, p.ID) != 1 {
			notFound()
		}
	})
	bus.wake(commandKey(id))
	w.WriteHeader(204)
}

// cleanJSON removes credentials from every text of a command's result: a read
// of a session goes to agents outside this computer.
func cleanJSON(raw json.RawMessage) json.RawMessage {
	var value any
	if err := decodeNumbers(raw, &value); err != nil {
		return raw // decode accepted it as JSON; a row from before is shown as it was refused
	}
	var clean func(v any) any
	clean = func(v any) any {
		switch v := v.(type) {
		case string:
			return redact.Text(v)
		case []any:
			for i := range v {
				v[i] = clean(v[i])
			}
		case map[string]any:
			for k := range v {
				v[k] = clean(v[k])
			}
		}
		return v
	}
	out, err := json.Marshal(clean(value))
	must(err)
	return out
}

func (s *Server) personalDevices(q queryer, account string, now int64) []personalDevice {
	devices := []personalDevice{}
	rows(q, func(rs *sql.Rows) {
		var d personalDevice
		var seen int64
		must(rs.Scan(&d.ID, &d.Label, &seen))
		d.Online, d.SeenAt = now-seen <= personalOnline, date(seen)
		devices = append(devices, d)
	}, `SELECT device,label,seen_at FROM personal_devices WHERE account=? ORDER BY seen_at DESC`, account)
	return devices
}

func (s *Server) personalSessions(q queryer, account string, now int64) []personalSession {
	sessions := []personalSession{}
	rows(q, func(rs *sql.Rows) {
		var v personalSession
		var seen int64
		must(rs.Scan(&v.Device, &v.ID, &v.Harness, &v.Label, &v.Cwd, &v.Branch, &v.State, &v.Busy, &v.Note, &v.Origin, &seen))
		v.Note, v.LastSeen = redact.Text(v.Note), date(seen)
		if now-seen > personalOnline {
			v.State = "unknown" // the computer stopped reporting
		}
		sessions = append(sessions, v)
	}, `SELECT device,session,harness,label,cwd,branch,state,busy,note,origin,last_seen FROM personal_sessions WHERE account=? ORDER BY last_seen DESC, session`, account)
	return sessions
}

func (s *Server) personalSnapshot(account string) map[string]any {
	var snapshot map[string]any
	s.read(func(tx *sql.Tx) {
		now := s.unix()
		snapshot = map[string]any{"devices": s.personalDevices(tx, account, now), "sessions": s.personalSessions(tx, account, now)}
	})
	return snapshot
}

func (s *Server) personalList(w http.ResponseWriter, r *http.Request) {
	defer admit(s.requestSlots)()
	respond(w, 200, s.personalSnapshot(s.bearer(r).ID))
}

type personalRequest struct {
	Kind    string          `json:"kind"`
	Device  string          `json:"device"`
	Session string          `json:"session_id"`
	Args    json.RawMessage `json:"args"`
}

func (s *Server) personalQueue(w http.ResponseWriter, r *http.Request) {
	var id string
	p := func() account {
		defer admit(s.requestSlots)()
		p := s.bearer(r)
		var in personalRequest
		decode(r, &in)
		id = s.personalSend(r.Context(), p.ID, in)
		return p
	}()
	s.personalAnswer(w, r, p, id, 202)
}

// personalSend queues a command for a computer of the account.
func (s *Server) personalSend(ctx context.Context, account string, in personalRequest) (id string) {
	in.Session = strings.ToLower(in.Session)
	if len(in.Args) == 0 {
		in.Args = json.RawMessage("{}")
	}
	var args map[string]any
	if !personalKinds[in.Kind] || len(in.Args) > personalMaxArgs || json.Unmarshal(in.Args, &args) != nil || args == nil ||
		(in.Session != "" && !personalSessionID.MatchString(in.Session)) || (in.Device != "" && !personalDeviceID.MatchString(in.Device)) ||
		(!personalDeviceKinds[in.Kind] && in.Session == "") || (personalDeviceKinds[in.Kind] && in.Kind != "start" && in.Session != "") {
		fail(400, "invalid_request", "Invalid personal command")
	}
	now := s.unix()
	id = secret(32)
	device := in.Device
	s.writeRequest(ctx, func(tx *sql.Tx) {
		s.personalExpire(tx, now)
		if in.Session != "" {
			var owner string
			if !scan(tx.QueryRow(`SELECT device FROM personal_sessions WHERE account=? AND session=?`, account, in.Session), &owner) || (device != "" && device != owner) {
				fail(404, "unknown_session", "No personal session of yours matches")
			}
			device = owner
		}
		if device == "" {
			// Start without a computer: the only one online.
			online := texts(tx, `SELECT device FROM personal_devices WHERE account=? AND seen_at>? ORDER BY seen_at DESC`, account, now-personalOnline)
			if len(online) != 1 {
				fail(409, "device_required", "Choose the computer (device) for the new session")
			}
			device = online[0]
		}
		var seen int64
		if !scan(tx.QueryRow(`SELECT seen_at FROM personal_devices WHERE account=? AND device=?`, account, device), &seen) {
			fail(404, "unknown_device", "No computer of yours matches")
		}
		if now-seen > personalOnline {
			fail(409, "device_offline", "That computer is not online (Megamind not running)")
		}
		if count(tx, `SELECT count(*) FROM personal_commands WHERE account=? AND state IN ('queued','taken')`, account) >= personalMaxQueued {
			fail(429, "rate_limited", "Too many pending personal commands")
		}
		exec(tx, `INSERT INTO personal_commands(id,account,device,kind,session,args,state,created_at,expires_at) VALUES(?,?,?,?,?,?,'queued',?,?)`,
			id, account, device, in.Kind, in.Session, string(in.Args), now, now+personalQueueTTL)
	})
	bus.wake(deviceKey(account, device))
	return id
}

func (s *Server) personalShow(w http.ResponseWriter, r *http.Request) {
	p := func() account { defer admit(s.requestSlots)(); return s.bearer(r) }()
	id := r.PathValue("id")
	if !tokenChars.MatchString(id) {
		notFound()
	}
	s.personalAnswer(w, r, p, id, 200)
}

func (s *Server) personalAnswer(w http.ResponseWriter, r *http.Request, p account, id string, status int) {
	c := s.personalWait(r.Context(), p.ID, id, waitParam(r))
	if c.finished() {
		status = 200
	}
	respond(w, status, c)
}

func (c personalCommand) finished() bool { return c.State != "queued" && c.State != "taken" }

// personalWait reads a command of the account, waiting for its end.
func (s *Server) personalWait(ctx context.Context, account, id string, wait time.Duration) personalCommand {
	// While waiting, don't read the payload (up to a megabyte) just to
	// decide whether to load it again.
	await(ctx, commandKey(id), wait, func() bool {
		return count(s.readDB, `SELECT count(*) FROM personal_commands WHERE id=? AND account=? AND state IN ('queued','taken') AND expires_at>?`, id, account, s.unix()) == 0
	})
	var c personalCommand
	var args, result string
	if !scan(s.readDB.QueryRow(`SELECT id,kind,device,session,args,CASE WHEN state IN ('queued','taken') AND expires_at<=? THEN 'expired' ELSE state END,result,error FROM personal_commands WHERE id=? AND account=?`, s.unix(), id, account),
		&c.ID, &c.Kind, &c.Device, &c.Session, &args, &c.State, &result, &c.Error) {
		notFound()
	}
	c.Args = json.RawMessage(args)
	if result != "" {
		c.Result = cleanJSON(json.RawMessage(result))
	}
	return c
}
