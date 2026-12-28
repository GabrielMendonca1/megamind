package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"

	"megamind/node/internal/remote"
)

// SpaceSessionsFeature is announced by mm in /v1/status and, per company, by
// a hub that accepts hello space_id (companies[].features).
const SpaceSessionsFeature = "space_sessions_v1"

// SessionSpace is the Space link of one local session. The hub is the only
// authority: "linked" means the hub accepted this session's hello with the
// Space; mm itself never treats the launch hint as proof.
type SessionSpace struct {
	State   string `json:"state"` // none | pending | linked | rejected
	Company string `json:"company,omitempty"`
	SpaceID string `json:"space_id,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

const (
	spaceNone     = "none"
	spacePending  = "pending"
	spaceLinked   = "linked"
	spaceRejected = "rejected"
)

// MEGAMIND_SPACE / POST /v1/sessions space: "<company>:<space_id>".
var spaceHint = regexp.MustCompile(`^([a-z0-9-]{1,40}):([a-z0-9]{15})$`)

// sessionSpaceFor validates the launch hint against the session's account
// and routed company. It never remaps: a hint for another company or account
// is rejected, and the session simply has no Space.
func (e *Engine) sessionSpaceFor(hint, account, company string) SessionSpace {
	if hint == "" {
		return SessionSpace{State: spaceNone}
	}
	m := spaceHint.FindStringSubmatch(hint)
	if m == nil {
		return SessionSpace{State: spaceRejected, Reason: "invalid_space"}
	}
	out := SessionSpace{State: spacePending, Company: m[1], SpaceID: m[2]}
	e.mu.Lock()
	a := e.st.Accounts[account]
	connected := a != nil && a.SignedIn && slices.ContainsFunc(a.Companies, func(c remote.Company) bool { return c.Slug == out.Company })
	e.mu.Unlock()
	switch {
	case account == "" || !connected:
		out.State, out.Reason = spaceRejected, "account_mismatch"
	case out.Company != company:
		// The hub checks the Space's project against the session's project,
		// which only the session's own company knows.
		out.State, out.Reason = spaceRejected, "project_mismatch"
	}
	return out
}

// spaceHubReason maps a hub refusal of hello space_id to a session reason.
// ok is false for failures unrelated to the Space.
func spaceHubReason(err error) (string, bool) {
	toolErr, ok := errors.AsType[*remote.ToolError](err)
	if !ok {
		return "", false
	}
	var refused struct {
		Error struct {
			Field  string
			Detail struct{ Reason, Field string }
		}
	}
	payload, _, _ := remote.ToolPayload(toolErr.Result)
	_ = json.Unmarshal(payload, &refused)
	switch toolErr.Code {
	case "space_locked":
		return "space_locked", true
	case "space_forbidden":
		if refused.Error.Detail.Reason == "project_mismatch" {
			return "project_mismatch", true
		}
		return "not_member", true
	case "invalid_request":
		// A hub that has the feature off again refuses the unknown field.
		if cmp.Or(refused.Error.Field, refused.Error.Detail.Field) == "space_id" {
			return "unsupported", true
		}
	}
	return "", false
}

// SessionSpaceView returns the Space state of one session (GET
// /v1/sessions/{id}/space).
func (e *Engine) SessionSpaceView(ctx context.Context, id string) (SessionSpace, error) {
	s, err := e.findSession(ctx, id)
	if err != nil {
		return SessionSpace{}, err
	}
	s.op.Lock()
	defer s.op.Unlock()
	return s.space, nil
}
