package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"megamind/node/internal/agentlogin"
	"megamind/node/internal/engine"
)

func usageError(w http.ResponseWriter, err error) {
	if errors.Is(err, engine.ErrAccountChanged) {
		fail(w, 409, "account_changed", nil)
		return
	}
	fail(w, 503, "usage_unavailable", nil)
}

// agentAccountCodes tells the app what to say; the message is never an Agent's or a file's text.
var agentAccountCodes = []struct {
	err    error
	status int
	code   string
}{
	{engine.ErrAccountChanged, 409, "account_changed"},
	{agentlogin.ErrChange, 400, "invalid_request"},
	{agentlogin.ErrName, 409, "name_taken"},
	{agentlogin.ErrGone, 404, "not_found"},
	{agentlogin.ErrInUse, 409, "in_use"},
	{agentlogin.ErrDrift, 409, "login_not_saved"},
	{agentlogin.ErrUnconfirmed, 502, "not_confirmed"},
}

func (s *Server) usageRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /v1/agent/accounts", companyWrite(func(w http.ResponseWriter, r *http.Request, account string) {
		var in agentlogin.Change
		if err := decode(r, &in); err != nil {
			fail(w, 400, "invalid_request", nil)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		err := s.E.ManageAgent(ctx, account, in)
		for _, known := range agentAccountCodes {
			if errors.Is(err, known.err) {
				fail(w, known.status, known.code, nil)
				return
			}
		}
		if err != nil {
			fail(w, 503, "agent_unavailable", nil)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	m.HandleFunc("GET /v1/agent/providers", companyWrite(func(w http.ResponseWriter, r *http.Request, account string) {
		w.Header().Set("Cache-Control", "no-store")
		providers, err := s.E.AgentProviders(account)
		if err != nil {
			usageError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"providers": providers})
	}))
	m.HandleFunc("GET /v1/usage", companyWrite(func(w http.ResponseWriter, r *http.Request, account string) {
		w.Header().Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		providers, err := s.E.Usage(ctx, account)
		if err != nil {
			usageError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"providers": providers})
	}))
	m.HandleFunc("POST /v1/usage/switch", companyWrite(func(w http.ResponseWriter, r *http.Request, account string) {
		var in struct{ Provider, Name string }
		if err := decode(r, &in); err != nil || in.Name == "" || in.Provider == "" {
			fail(w, 400, "invalid_request", nil)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		if err := s.E.SwitchAgent(ctx, account, in.Provider, in.Name); err != nil {
			usageError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
}
