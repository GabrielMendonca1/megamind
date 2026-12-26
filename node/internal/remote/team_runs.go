package remote

import (
	"context"
	"net/http"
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
}

func (h *Hub) TeamRun(ctx context.Context, c Company, bearer, id string, r TeamRunReport) error {
	return do(ctx, h.HTTP, request{method: http.MethodPost, url: c.API() + "/teams/runs/" + id, bearer: bearer, json: r})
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
}

func (h *Hub) Teams(ctx context.Context, c Company, bearer string) ([]Team, error) {
	var out struct {
		Items []Team `json:"items"`
	}
	err := do(ctx, h.HTTP, request{url: c.API() + "/teams", bearer: bearer, out: &out})
	return out.Items, err
}
