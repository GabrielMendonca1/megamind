package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Personal area: the sessions of an account's computers that belong to no
// company. It is a category of its own, isolated per account: only the
// account's own credentials (mm, or a connector the account authorized, such
// as the Duet broker) can list or control them. Company hubs never see it.
//
// mm reports a snapshot per computer (device) and takes commands from a
// queue; the owner's clients queue commands (read, send, start, stop) and
// wait for the result. The site stores no conversation: a read result lives
// only until it is fetched or expires.

// brokerClient is the OAuth client of the Megamind broker (Duet connector).
// Its redirects come from CONTROL_BROKER_REDIRECTS; without them it is off.
const brokerClient = "megamind-broker"

var brokerRedirects = map[string]bool{}

func loadBrokerRedirects() error {
	brokerRedirects = map[string]bool{}
	for _, raw := range strings.Split(os.Getenv("CONTROL_BROKER_REDIRECTS"), ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if !strings.HasPrefix(raw, "https://") || strings.ContainsAny(raw, "?#") {
			return errInvalidBrokerRedirect
		}
		brokerRedirects[raw] = true
	}
	return nil
}

type configError string

func (e configError) Error() string { return string(e) }

const errInvalidBrokerRedirect = configError("CONTROL_BROKER_REDIRECTS: use exact https URLs without query or fragment")

func renewableClient(client string) bool {
	return client == appClient || (client == brokerClient && len(brokerRedirects) > 0)
}

func clientLabel(client string) string {
	if client == brokerClient {
		return "Duet (Megamind broker): suas sessões pessoais"
	}
	return client
}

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
		list := b.waiters[key]
		for i, c := range list {
			if c == ch {
				list = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(list) == 0 {
			delete(b.waiters, key)
		} else {
			b.waiters[key] = list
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

// personalBearer accepts the account's own app (mm, Desktop) and, for the
// owner routes, the broker connector the account authorized.
func (s *site) personalBearer(r *http.Request, broker bool) principal {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	var p principal
	clients := []any{appClient, appClient}
	if broker && len(brokerRedirects) > 0 {
		clients[1] = brokerClient
	}
	if !ok || !tokenChars.MatchString(token) || !scan(s.readDB.QueryRow(`SELECT a.id,a.email,a.name,f.client FROM access_tokens t JOIN families f ON t.family=f.id JOIN accounts a ON a.id=f.account WHERE t.hash=? AND t.expires_at>? AND f.revoked=0 AND f.client IN (?,?)`, append([]any{hash(token), s.unix()}, clients...)...), &p.ID, &p.Email, &p.Name, &p.Client) {
		fail(401, "invalid_token", "A valid site access token is required")
	}
	return p
}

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
	if d := time.Duration(n) * time.Second; d < personalWaitMax {
		return d
	}
	return personalWaitMax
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

func (s *site) personalRoutes(m *http.ServeMux) {
	// Computer side (mm): snapshot and command queue.
	m.HandleFunc("PUT /api/me/personal/devices/{device}", s.personalReport)
	m.HandleFunc("DELETE /api/me/personal/devices/{device}", s.personalForget)
	m.HandleFunc("GET /api/me/personal/devices/{device}/commands", s.personalTake)
	m.HandleFunc("POST /api/me/personal/commands/{id}/result", s.personalResult)
	// Owner side (mm, Desktop, Duet broker): list and control.
	m.HandleFunc("GET /api/me/personal", s.personalList)
	m.HandleFunc("GET /api/me/personal/events", s.personalEvents)
	m.HandleFunc("POST /api/me/personal/commands", s.personalQueue)
	m.HandleFunc("GET /api/me/personal/commands/{id}", s.personalShow)
	// The account's link with the Duet (broker): state and disconnect. Only the
	// account's own app manages it; the broker cannot.
	m.HandleFunc("GET /api/me/personal/duet", s.personalDuet)
	m.HandleFunc("DELETE /api/me/personal/duet", s.personalDuetDisconnect)
}

// duetConnected reports a live broker login of the account (a refresh token
// it can still use).
func (s *site) duetConnected(q queryer, account string) bool {
	return count(q, `SELECT EXISTS(SELECT 1 FROM families f JOIN refresh_tokens t ON t.family=f.id WHERE f.account=? AND f.client=? AND f.revoked=0 AND t.spent=0 AND t.expires_at>?)`, account, brokerClient, s.unix()) == 1
}

func (s *site) personalDuet(w http.ResponseWriter, r *http.Request) {
	defer admit(s.requestSlots)()
	p := s.personalBearer(r, false)
	respond(w, 200, map[string]any{"connected": s.duetConnected(s.readDB, p.ID)})
}

// personalDuetDisconnect revokes every broker login of the account: the
// Duet stops reaching the personal area at once (access tokens included).
func (s *site) personalDuetDisconnect(w http.ResponseWriter, r *http.Request) {
	defer admit(s.requestSlots)()
	p := s.personalBearer(r, false)
	var revoked int64
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		revoked = exec(tx, `UPDATE families SET revoked=1 WHERE account=? AND client=? AND revoked=0`, p.ID, brokerClient)
	})
	log.Printf("personal: duet disconnected account=%s families=%d", p.ID, revoked)
	w.WriteHeader(204)
}

// personalPath reports routes that manage their own request slot because
// they may wait.
func personalPath(path string) bool { return strings.HasPrefix(path, "/api/me/personal") }

func (s *site) personalReport(w http.ResponseWriter, r *http.Request) {
	defer admit(s.requestSlots)()
	p := s.personalBearer(r, false)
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
	}
	now := s.unix()
	changed := false
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		var seen int64
		wasOnline := scan(tx.QueryRow(`SELECT seen_at FROM personal_devices WHERE account=? AND device=?`, p.ID, device), &seen) && now-seen <= personalOnline
		before := personalSnapshotOf(tx, p.ID, device)
		exec(tx, `DELETE FROM personal_devices WHERE account=? AND seen_at<?`, p.ID, now-personalDeviceAge)
		if count(tx, `SELECT count(*) FROM personal_devices WHERE account=? AND device<>?`, p.ID, device) >= personalMaxDevices {
			exec(tx, `DELETE FROM personal_devices WHERE account=? AND device=(SELECT device FROM personal_devices WHERE account=? AND device<>? ORDER BY seen_at LIMIT 1)`, p.ID, p.ID, device)
		}
		exec(tx, `INSERT INTO personal_devices(account,device,label,seen_at) VALUES(?,?,?,?) ON CONFLICT(account,device) DO UPDATE SET label=excluded.label,seen_at=excluded.seen_at`, p.ID, device, in.Label, now)
		exec(tx, `DELETE FROM personal_sessions WHERE account=? AND device=?`, p.ID, device)
		for _, v := range in.Sessions {
			// A session id belongs to one computer; the latest report wins.
			exec(tx, `INSERT INTO personal_sessions(account,device,session,harness,label,cwd,branch,state,busy,note,origin,last_seen) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
				ON CONFLICT(account,session) DO UPDATE SET device=excluded.device,harness=excluded.harness,label=excluded.label,cwd=excluded.cwd,branch=excluded.branch,state=excluded.state,busy=excluded.busy,note=excluded.note,origin=excluded.origin,last_seen=excluded.last_seen`,
				p.ID, device, v.ID, v.Harness, v.Label, v.Cwd, v.Branch, v.State, v.Busy, v.Note, v.Origin, now)
		}
		changed = s.personalReportEvents(tx, p.ID, device, in.Label, before, personalSnapshotOf(tx, p.ID, device), wasOnline)
		s.personalPruneEvents(tx)
	})
	if changed {
		bus.wake(eventsKey(p.ID))
	}
	respond(w, 200, map[string]any{"ok": true, "online_seconds": personalOnline})
}

func (s *site) personalForget(w http.ResponseWriter, r *http.Request) {
	defer admit(s.requestSlots)()
	p := s.personalBearer(r, false)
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

func (s *site) personalExpire(tx *sql.Tx, now int64) {
	exec(tx, `UPDATE personal_commands SET state='expired',done_at=? WHERE state IN ('queued','taken') AND expires_at<=?`, now, now)
	exec(tx, `DELETE FROM personal_commands WHERE state IN ('done','failed','expired') AND done_at<=?`, now-personalKeepResult)
}

func (s *site) personalTake(w http.ResponseWriter, r *http.Request) {
	p := func() principal { defer admit(s.requestSlots)(); return s.personalBearer(r, false) }()
	device := r.PathValue("device")
	if !personalDeviceID.MatchString(device) {
		fail(400, "invalid_request", "Invalid device")
	}
	pending := func() bool {
		return count(s.readDB, `SELECT count(*) FROM personal_commands WHERE account=? AND device=? AND state='queued' AND expires_at>?`, p.ID, device, s.unix()) > 0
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
			}, `SELECT id,kind,session,args FROM personal_commands WHERE account=? AND device=? AND state='queued' ORDER BY created_at LIMIT 8`, p.ID, device)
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

func (s *site) personalResult(w http.ResponseWriter, r *http.Request) {
	defer admit(s.requestSlots)()
	p := s.personalBearer(r, false)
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
	now := s.unix()
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		if exec(tx, `UPDATE personal_commands SET state=?,result=?,error=?,done_at=? WHERE id=? AND account=? AND state='taken'`, state, string(in.Result), in.Error, now, id, p.ID) != 1 {
			notFound()
		}
	})
	bus.wake(commandKey(id))
	w.WriteHeader(204)
}

func (s *site) personalSnapshot(q queryer, account string) ([]personalDevice, []personalSession) {
	now := s.unix()
	devices := []personalDevice{}
	rows(q, func(rs *sql.Rows) {
		var d personalDevice
		var seen int64
		must(rs.Scan(&d.ID, &d.Label, &seen))
		d.Online, d.SeenAt = now-seen <= personalOnline, date(seen)
		devices = append(devices, d)
	}, `SELECT device,label,seen_at FROM personal_devices WHERE account=? ORDER BY seen_at DESC`, account)
	sessions := []personalSession{}
	rows(q, func(rs *sql.Rows) {
		var v personalSession
		var seen int64
		must(rs.Scan(&v.Device, &v.ID, &v.Harness, &v.Label, &v.Cwd, &v.Branch, &v.State, &v.Busy, &v.Note, &v.Origin, &seen))
		v.LastSeen = date(seen)
		if now-seen > personalOnline {
			v.State = "unknown" // the computer stopped reporting
		}
		sessions = append(sessions, v)
	}, `SELECT device,session,harness,label,cwd,branch,state,busy,note,origin,last_seen FROM personal_sessions WHERE account=? ORDER BY last_seen DESC, session`, account)
	return devices, sessions
}

func (s *site) personalList(w http.ResponseWriter, r *http.Request) {
	defer admit(s.requestSlots)()
	p := s.personalBearer(r, true)
	var devices []personalDevice
	var sessions []personalSession
	s.read(func(tx *sql.Tx) { devices, sessions = s.personalSnapshot(tx, p.ID) })
	respond(w, 200, map[string]any{"devices": devices, "sessions": sessions})
}

func (s *site) personalQueue(w http.ResponseWriter, r *http.Request) {
	var p principal
	var id string
	func() {
		defer admit(s.requestSlots)()
		p = s.personalBearer(r, true)
		var in struct {
			Kind    string          `json:"kind"`
			Device  string          `json:"device"`
			Session string          `json:"session_id"`
			Args    json.RawMessage `json:"args"`
		}
		decode(r, &in)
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
		s.writeRequest(r.Context(), func(tx *sql.Tx) {
			s.personalExpire(tx, now)
			device := in.Device
			if in.Session != "" {
				var owner string
				if !scan(tx.QueryRow(`SELECT device FROM personal_sessions WHERE account=? AND session=?`, p.ID, in.Session), &owner) || (device != "" && device != owner) {
					fail(404, "unknown_session", "No personal session of yours matches")
				}
				device = owner
			}
			if device == "" {
				// Start without a computer: the only one online.
				var online []string
				rows(tx, func(rs *sql.Rows) { var d string; must(rs.Scan(&d)); online = append(online, d) },
					`SELECT device FROM personal_devices WHERE account=? AND seen_at>? ORDER BY seen_at DESC`, p.ID, now-personalOnline)
				if len(online) != 1 {
					fail(409, "device_required", "Choose the computer (device) for the new session")
				}
				device = online[0]
			}
			var seen int64
			if !scan(tx.QueryRow(`SELECT seen_at FROM personal_devices WHERE account=? AND device=?`, p.ID, device), &seen) {
				fail(404, "unknown_device", "No computer of yours matches")
			}
			if now-seen > personalOnline {
				fail(409, "device_offline", "That computer is not online (Megamind not running)")
			}
			if count(tx, `SELECT count(*) FROM personal_commands WHERE account=? AND state IN ('queued','taken')`, p.ID) >= personalMaxQueued {
				fail(429, "rate_limited", "Too many pending personal commands")
			}
			exec(tx, `INSERT INTO personal_commands(id,account,device,kind,session,args,state,created_at,expires_at) VALUES(?,?,?,?,?,?,'queued',?,?)`,
				id, p.ID, device, in.Kind, in.Session, string(in.Args), now, now+personalQueueTTL)
			in.Device = device
		})
		bus.wake(deviceKey(p.ID, in.Device))
	}()
	s.personalAnswer(w, r, p, id, 202)
}

func (s *site) personalShow(w http.ResponseWriter, r *http.Request) {
	p := func() principal { defer admit(s.requestSlots)(); return s.personalBearer(r, true) }()
	id := r.PathValue("id")
	if !tokenChars.MatchString(id) {
		notFound()
	}
	s.personalAnswer(w, r, p, id, 200)
}

func (s *site) personalAnswer(w http.ResponseWriter, r *http.Request, p principal, id string, status int) {
	load := func() (c personalCommand, found bool) {
		var args, result string
		found = scan(s.readDB.QueryRow(`SELECT id,kind,device,session,args,CASE WHEN state IN ('queued','taken') AND expires_at<=? THEN 'expired' ELSE state END,result,error FROM personal_commands WHERE id=? AND account=?`, s.unix(), id, p.ID),
			&c.ID, &c.Kind, &c.Device, &c.Session, &args, &c.State, &result, &c.Error)
		c.Args = json.RawMessage(args)
		if result != "" {
			c.Result = json.RawMessage(result)
		}
		return
	}
	await(r.Context(), commandKey(id), waitParam(r), func() bool {
		c, found := load()
		return !found || (c.State != "queued" && c.State != "taken")
	})
	c, found := load()
	if !found {
		notFound()
	}
	if c.State != "queued" && c.State != "taken" {
		status = 200
	}
	respond(w, status, c)
}
