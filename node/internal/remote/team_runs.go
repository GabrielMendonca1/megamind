package remote

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"
)

// TeamRunReport is what mm saw of a run (server/internal/megamind/teams_run.go).
type TeamRunReport struct {
	State   string  `json:"state"` // working or ended
	EndedBy string  `json:"ended_by,omitempty"`
	Status  string  `json:"status,omitempty"`
	Text    string  `json:"text,omitempty"`
	Cost    float64 `json:"cost"`
	Model   string  `json:"model,omitempty"`
	Commit  string  `json:"commit,omitempty"`
	Branch  string  `json:"branch,omitempty"`
	Changed bool    `json:"changed,omitempty"`
	Memory  *string `json:"memory,omitempty"`
	Seen    *int    `json:"seen,omitempty"`    // workers only, including zero
	Private bool    `json:"private,omitempty"` // the hive only: it opened a chat or an email
}

// Signal is something open that mm saw without a model (docs/design/hive.md).
type Signal struct {
	Key     string `json:"key"`
	Kind    string `json:"kind"`
	Project string `json:"project"`
	Title   string `json:"title,omitempty"` // never of a chat or an email
	Ref     string `json:"ref,omitempty"`
	Outside bool   `json:"outside"`
}

func (h *Hub) Signals(ctx context.Context, c Company, bearer string, signals []Signal) error {
	return do(ctx, h.HTTP, request{method: http.MethodPost, url: c.API() + "/hive/signals", bearer: bearer, json: map[string]any{"signals": signals}})
}

// HiveState is what a computer that runs the hive, or could, says of itself
// (docs/design/mm-app.md): never a login, an address, a chat or an error text.
type HiveState struct {
	Accounts []HiveAccount    `json:"accounts"`
	Projects HiveProjectCount `json:"projects"`
	LookedAt string           `json:"looked_at,omitempty"` // RFC 3339; none when it never looked
}

type HiveAccount struct {
	Name      string     `json:"name"` // github, claude, chatgpt, whatsapp or gmail
	Connected bool       `json:"connected"`
	Session   *HiveQuota `json:"session,omitempty"`
	Week      *HiveQuota `json:"week,omitempty"`
	Allowed   int        `json:"allowed,omitempty"` // chats
}

type HiveQuota struct {
	Used   float64 `json:"used"`             // percent
	Resets int64   `json:"resets,omitempty"` // Unix milliseconds
}

type HiveProjectCount struct {
	On     bool `json:"on"`
	Here   int  `json:"here"`
	Failed int  `json:"failed"`
}

func (h *Hub) HiveState(ctx context.Context, c Company, bearer string, state HiveState) error {
	return do(ctx, h.HTTP, request{method: http.MethodPost, url: c.API() + "/hive/state", bearer: bearer, json: state})
}

type TeamRunUpdate struct {
	News []WorkerNews `json:"news"`
}

type WorkerNews struct {
	Seq  int    `json:"seq"`
	Kind string `json:"kind"`
	By   string `json:"by"`
	Text string `json:"text"`
	// Direct: another worker wrote it to this one alone. A server before direct
	// messages never says it, and mm 0.11.0 reads it as any other finding.
	Direct bool `json:"direct,omitempty"`
}

func (h *Hub) TeamRun(ctx context.Context, c Company, bearer, id string, r TeamRunReport) (TeamRunUpdate, error) {
	req := request{method: http.MethodPost, url: c.API() + "/teams/runs/" + id, bearer: bearer, json: r}
	var raw json.RawMessage
	if r.State == "working" && r.Seen != nil {
		req.out, req.allowNoContent = &raw, true
	}
	if err := do(ctx, h.HTTP, req); err != nil || raw == nil {
		return TeamRunUpdate{}, err
	}
	// Check the bytes before Unmarshal can replace bad UTF-8. Never take part
	// of a batch: its last number would hide anything we left out.
	bad := errors.New("invalid worker news")
	var out TeamRunUpdate
	if !utf8.Valid(raw) || json.Unmarshal(raw, &out) != nil || len(out.News) > 256 {
		return TeamRunUpdate{}, bad
	}
	last := *r.Seen
	for _, n := range out.News {
		if n.Seq <= last || n.Text == "" || len(n.Text) > 32<<10 || strings.ContainsRune(n.Text+n.By, 0) || n.Kind != "correction" && n.Kind != "finding" {
			return TeamRunUpdate{}, bad
		}
		last = n.Seq
	}
	return out, nil
}

// TeamApproval is an act a team asks a person for.
type TeamApproval struct {
	Title   string `json:"title"`
	Why     string `json:"why"`
	Command string `json:"command"`
	Commit  string `json:"commit"`
	Base    string `json:"base"`
	Branch  string `json:"branch"`
	Files   string `json:"files"`
	Diff    string `json:"diff"`
	Cut     bool   `json:"cut"`
	Seen    *int   `json:"seen,omitempty"` // workers only: the last correction the session had read when it asked
}

func (h *Hub) TeamApproval(ctx context.Context, c Company, bearer, run string, a TeamApproval) (map[string]any, error) {
	var out map[string]any
	err := do(ctx, h.HTTP, request{method: http.MethodPost, url: c.API() + "/teams/runs/" + run + "/approvals", bearer: bearer, json: a, out: &out})
	return out, err
}

// TeamsStop turns every team of the company off.
func (h *Hub) TeamsStop(ctx context.Context, c Company, bearer string) error {
	return do(ctx, h.HTTP, request{method: http.MethodPost, url: c.API() + "/teams/stop", bearer: bearer, json: map[string]any{}})
}

// Team is one of the company's teams, as mm teams prints it.
type Team struct {
	Name     string  `json:"name"`
	State    string  `json:"state"`
	Model    string  `json:"model"`
	Project  string  `json:"project"`
	LimitUSD float64 `json:"limit_usd"`
	SpentUSD float64 `json:"spent_usd"`
	// Of the hive: where it runs.
	Kind    string `json:"kind,omitempty"`
	Device  string `json:"device,omitempty"`
	Enabled bool   `json:"enabled,omitempty"`
	// How often it looks. A server before hive_v2 does not say.
	LookMinutes int `json:"look_minutes,omitempty"`
	// Projects of the company that are nobody's private ones.
	Projects []string `json:"projects,omitempty"`
}

func (h *Hub) Teams(ctx context.Context, c Company, bearer string) ([]Team, error) {
	var out struct {
		Items []Team `json:"items"`
	}
	err := do(ctx, h.HTTP, request{url: c.API() + "/teams", bearer: bearer, out: &out})
	return out.Items, err
}
