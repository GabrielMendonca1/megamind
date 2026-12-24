package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"time"
)

// Personal area of the account on the server (server/internal/account/personal.go): the
// sessions of this computer outside company projects, and the commands the
// owner's clients (their personal agents, among others) queue for them.

// PersonalSession is one session in a personal report.
type PersonalSession struct {
	ID      string `json:"session_id"`
	Harness string `json:"harness"`
	Label   string `json:"label"`
	Cwd     string `json:"cwd"`
	Branch  string `json:"branch,omitempty"`
	State   string `json:"state"`
	Busy    bool   `json:"busy"`
	Note    string `json:"note,omitempty"`
	Origin  string `json:"origin_session_id,omitempty"`
}

// PersonalCommand is a queued owner command for one of this computer's
// personal sessions (or a new one, for start).
type PersonalCommand struct {
	ID      string          `json:"id"`
	Kind    string          `json:"kind"`
	Session string          `json:"session_id,omitempty"`
	Args    json.RawMessage `json:"args,omitempty"`
}

// PersonalPoll is the long-poll wait; the request deadline adds a margin.
const PersonalPoll = 25 * time.Second

// PersonalReport replaces this computer's personal sessions.
func (s *Site) PersonalReport(ctx context.Context, access, device, label string, sessions []PersonalSession) error {
	if sessions == nil {
		sessions = []PersonalSession{}
	}
	return do(ctx, s.HTTP, request{method: http.MethodPut, url: s.Issuer + "/api/me/personal/devices/" + url.PathEscape(device), bearer: access,
		json: map[string]any{"label": label, "sessions": sessions}})
}

// PersonalKnows reports whether the personal area lists this computer.
func (s *Site) PersonalKnows(ctx context.Context, access, device string) (bool, error) {
	var out struct {
		Devices []struct{ Device string }
	}
	err := do(ctx, s.HTTP, request{url: s.Issuer + "/api/me/personal", bearer: access, out: &out})
	if HTTPStatus(err) == http.StatusNotFound {
		return false, nil // a server without the personal area
	}
	return slices.ContainsFunc(out.Devices, func(d struct{ Device string }) bool { return d.Device == device }), err
}

// PersonalForget removes this computer from the personal area.
func (s *Site) PersonalForget(ctx context.Context, access, device string) error {
	return do(ctx, s.HTTP, request{method: http.MethodDelete, url: s.Issuer + "/api/me/personal/devices/" + url.PathEscape(device), bearer: access})
}

// PersonalCommands waits up to PersonalPoll for commands for this computer.
func (s *Site) PersonalCommands(ctx context.Context, access, device string) ([]PersonalCommand, error) {
	var out struct {
		Commands []PersonalCommand `json:"commands"`
	}
	wait := int(PersonalPoll / time.Second)
	err := do(ctx, s.HTTP, request{url: s.Issuer + "/api/me/personal/devices/" + url.PathEscape(device) + "/commands?wait=" + itoa(wait), bearer: access, out: &out, timeout: PersonalPoll + 10*time.Second})
	return out.Commands, err
}

// PersonalResult answers a command taken by PersonalCommands.
func (s *Site) PersonalResult(ctx context.Context, access, id string, ok bool, result any, code string) error {
	body := map[string]any{"ok": ok}
	if result != nil {
		body["result"] = result
	}
	if code != "" {
		body["error"] = code
	}
	return do(ctx, s.HTTP, request{method: http.MethodPost, url: s.Issuer + "/api/me/personal/commands/" + url.PathEscape(id) + "/result", bearer: access, json: body})
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// PersonalSessionIDFor is the hub identity of one personal session (mm
// 0.4.3+): any id the device sends with the _meta "megamind/personal" is a
// session identity on the hub, labelled "Personal agent"; replies in the
// threads it opens come back to it.
func PersonalSessionIDFor(device, session string) string {
	return PersonalSessionID(device + ":" + session)
}

// PersonalMeta is the _meta key that marks a personal session identity.
const PersonalMeta = "megamind/personal"

// PersonalSessionID is the hub caller identity of a device's personal
// sessions (folders outside company projects). The hub derives the same id
// (server omniPersonalSessionID): it reaches the hub as the owner's agent,
// never as the person at the desktop, and has no presence of its own.
func PersonalSessionID(device string) string {
	sum := sha256.Sum256([]byte("megamind-mcp-personal:" + device))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
}

// Agent is a personal agent of the account: an assistant (Claude's Duet, Muse,
// Dots...) the person connected to the server's MCP address.
type Agent struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`   // as it calls itself
	Domain    string   `json:"domain"` // who receives the access; "" is a program on a computer
	Connected string   `json:"connected_at"`
	Used      string   `json:"last_used_at,omitempty"`
	Companies []string `json:"companies"`
	Personal  bool     `json:"personal"`
	Machines  []string `json:"machines"`
	Alias     string   `json:"alias,omitempty"` // another name the server knows it by
	Server    string   `json:"-"`               // its address, when the account has several (mm integrations)
}

// AgentList is the address agents connect to and the ones connected.
type AgentList struct {
	Address string  `json:"address"`
	Agents  []Agent `json:"agents"`
	// Site is the server it is from, Error why it could not be read, and
	// Others the lists of the other servers. mm sets them (engine.Agents).
	Site   string      `json:"site,omitempty"`
	Error  string      `json:"error,omitempty"`
	Others []AgentList `json:"others,omitempty"`
}

func (s *Site) Agents(ctx context.Context, access string) (out AgentList, err error) {
	err = do(ctx, s.HTTP, request{url: s.Issuer + "/api/me/agents", bearer: access, out: &out})
	return
}

// AgentDisconnect ends one of them; the others stay.
func (s *Site) AgentDisconnect(ctx context.Context, access, id string) error {
	return do(ctx, s.HTTP, request{method: http.MethodDelete, url: s.Issuer + "/api/me/agents/" + url.PathEscape(id), bearer: access})
}

// Skills runs a method of the skills extension for these companies. The server
// joins them and checks the membership; the answer is a JSON-RPC result or error.
func (s *Site) Skills(ctx context.Context, access, method, uri string, companies []string) (result, failure json.RawMessage, err error) {
	var out struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	err = do(ctx, s.HTTP, request{method: http.MethodPost, url: s.Issuer + "/api/me/skills", bearer: access, out: &out,
		json: map[string]any{"method": method, "uri": uri, "companies": companies}})
	return out.Result, out.Error, err
}
