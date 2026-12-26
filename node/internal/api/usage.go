package api

import (
	"net/http"
	"time"

	"megamind/node/internal/agentlogin"
	"megamind/node/internal/engine"
)

var usageRefusals = []refusal{
	on(engine.ErrAccountChanged, 409, "account_changed").quietly(),
	or(503, "usage_unavailable").quietly(),
}

// agentRefusals tells the app what to say; the message is never an Agent's or a file's text.
var agentRefusals = []refusal{
	on(engine.ErrAccountChanged, 409, "account_changed").quietly(),
	on(agentlogin.ErrChange, 400, "invalid_request").quietly(),
	on(agentlogin.ErrName, 409, "name_taken").quietly(),
	on(agentlogin.ErrGone, 404, "not_found").quietly(),
	on(agentlogin.ErrInUse, 409, "in_use").quietly(),
	on(agentlogin.ErrDrift, 409, "login_not_saved").quietly(),
	on(agentlogin.ErrUnconfirmed, 502, "not_confirmed").quietly(),
	or(503, "agent_unavailable").quietly(),
}

func (s *Server) usageRoutes(m *http.ServeMux) {
	// A body mm refuses is not quoted back: it may hold a login.
	quietBody := func(w http.ResponseWriter, r *http.Request, v any) error {
		if looseBody(w, r, v) != nil {
			return badRequest(nil)
		}
		return nil
	}
	m.HandleFunc("POST /v1/agent/accounts", companyWrite(limited(30*time.Second, tell(quietBody, func(r *http.Request, in agentlogin.Change) (any, error) {
		return nil, s.E.ManageAgent(r.Context(), account(r), in)
	}, agentRefusals...))))
	m.HandleFunc("GET /v1/agent/providers", companyWrite(ask(func(r *http.Request) (any, error) {
		providers, err := s.E.AgentProviders(account(r))
		return map[string]any{"providers": providers}, err
	}, usageRefusals...)))
	m.HandleFunc("GET /v1/usage", companyWrite(limited(20*time.Second, ask(func(r *http.Request) (any, error) {
		providers, err := s.E.Usage(r.Context(), account(r))
		return map[string]any{"providers": providers}, err
	}, usageRefusals...))))
	type login struct{ Provider, Name string }
	m.HandleFunc("POST /v1/usage/switch", companyWrite(limited(20*time.Second, tell(quietBody, func(r *http.Request, in login) (any, error) {
		if in.Name == "" || in.Provider == "" {
			return nil, badRequest(nil)
		}
		return nil, s.E.SwitchAgent(r.Context(), account(r), in.Provider, in.Name)
	}, usageRefusals...))))
}
