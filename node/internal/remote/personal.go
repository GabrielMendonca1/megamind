package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"time"
)

// Personal area of the account on the server (server/internal/account/personal.go): the
// sessions of this computer outside company projects, and the commands the
// owner's clients (the Duet connector, among others) queue for them.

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

// PersonalDuet reports whether the account is linked to the Duet connector.
func (s *Site) PersonalDuet(ctx context.Context, access string) (bool, error) {
	var out struct {
		Connected bool `json:"connected"`
	}
	err := do(ctx, s.HTTP, request{url: s.Issuer + "/api/me/personal/duet", bearer: access, out: &out})
	return out.Connected, err
}

// PersonalDuetForget revokes the Duet connector's link with the account.
func (s *Site) PersonalDuetForget(ctx context.Context, access string) error {
	return do(ctx, s.HTTP, request{method: http.MethodDelete, url: s.Issuer + "/api/me/personal/duet", bearer: access})
}
