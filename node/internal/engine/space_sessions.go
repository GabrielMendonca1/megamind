package engine

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"sync"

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

// hubFeatures remembers what each company's hub announced in hello, per
// account. Not persisted.
type hubFeatures struct {
	mu  sync.Mutex
	all map[string]map[string][]string
}

func (h *hubFeatures) set(account, slug string, payload map[string]any) {
	list, ok := payload["features"].([]any)
	if !ok || account == "" || slug == "" {
		return
	}
	features := make([]string, 0, len(list))
	for _, v := range list {
		if s, ok := v.(string); ok && plainSessionField(s, 64) {
			features = append(features, s)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.all == nil {
		h.all = map[string]map[string][]string{}
	}
	if h.all[account] == nil {
		h.all[account] = map[string][]string{}
	}
	h.all[account][slug] = features
}

// get returns the announced features and whether a hello was seen at all.
func (h *hubFeatures) get(account, slug string) ([]string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	features, ok := h.all[account][slug]
	return slices.Clone(features), ok
}

// hubFeatureList never returns nil. It takes only the features lock, so the
// caller may hold e.mu.
func (e *Engine) hubFeatureList(account, slug string) []string {
	features, _ := e.features.get(account, slug)
	if features == nil {
		features = []string{}
	}
	return features
}

// HubFeatures returns what the hub of slug announced for the active account.
func (e *Engine) HubFeatures(slug string) []string {
	e.mu.Lock()
	account := e.st.Active
	e.mu.Unlock()
	features, _ := e.features.get(account, slug)
	return features
}

// spaceHubReason maps a hub refusal of hello space_id to a session reason.
// ok is false for failures unrelated to the Space.
func spaceHubReason(err error) (string, bool) {
	var toolErr *remote.ToolError
	if !errors.As(err, &toolErr) {
		return "", false
	}
	switch toolErr.Code {
	case "space_locked":
		return "space_locked", true
	case "space_forbidden":
		reason := "not_member"
		if r := toolErrorReason(toolErr); r == "not_member" || r == "project_mismatch" || r == "guest" {
			reason = r
		}
		return reason, true
	case "invalid_request":
		// A hub that has the feature off again refuses the unknown field.
		if toolErrorField(toolErr) == "space_id" {
			return "unsupported", true
		}
	}
	return "", false
}

func toolErrorPayload(toolErr *remote.ToolError) map[string]any {
	var result struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(toolErr.Result, &result) != nil || len(result.Content) == 0 {
		return nil
	}
	var payload struct {
		Error map[string]any `json:"error"`
	}
	if json.Unmarshal([]byte(result.Content[0].Text), &payload) != nil {
		return nil
	}
	return payload.Error
}

func toolErrorReason(toolErr *remote.ToolError) string {
	detail, _ := toolErrorPayload(toolErr)["detail"].(map[string]any)
	reason, _ := detail["reason"].(string)
	return reason
}

func toolErrorField(toolErr *remote.ToolError) string {
	failure := toolErrorPayload(toolErr)
	if field, _ := failure["field"].(string); field != "" {
		return field
	}
	detail, _ := failure["detail"].(map[string]any)
	field, _ := detail["field"].(string)
	return field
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
