package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"megamind/node/internal/engine"
)

func usageError(w http.ResponseWriter, err error) {
	if errors.Is(err, engine.ErrAccountChanged) {
		fail(w, 409, "account_changed", nil)
		return
	}
	fail(w, 503, "usage_unavailable", nil)
}

func (s *Server) usageRoutes(m *http.ServeMux) {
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
