package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"megamind/node/internal/engine"
)

func (s *Server) outboxRoutes(m *http.ServeMux) {
	e := s.E
	m.HandleFunc("GET /v1/outbox", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, e.Outbox())
	})
	m.HandleFunc("PUT /v1/outbox/settings", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Auto *bool `json:"auto"`
		}
		if err := decode(r, &in); err != nil || in.Auto == nil {
			fail(w, 400, "invalid_request", err)
			return
		}
		v, err := e.SetOutboxAuto(*in.Auto)
		if err != nil {
			fail(w, 500, "save_failed", err)
			return
		}
		writeJSON(w, 200, v)
	})
	m.HandleFunc("POST /v1/outbox/{id}/send", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Result *string `json:"result"`
		}
		if err := decode(r, &in); err != nil {
			fail(w, 400, "invalid_request", err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		reply, err := e.SendOutbox(ctx, r.PathValue("id"), in.Result)
		if errors.Is(err, engine.ErrOutboxNotFound) {
			fail(w, 404, "not_found", err)
			return
		}
		var refused *engine.OutboxHubError
		if errors.As(err, &refused) {
			writeJSON(w, 409, map[string]any{"error": "hub_rejected", "message": err.Error(), "hub": refused})
			return
		}
		if err != nil {
			fail(w, 502, "hub_unavailable", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(200)
		_, _ = w.Write(reply)
	})
	m.HandleFunc("POST /v1/outbox/{id}/hold", func(w http.ResponseWriter, r *http.Request) {
		item, err := e.HoldOutbox(r.PathValue("id"))
		if errors.Is(err, engine.ErrOutboxNotFound) {
			fail(w, 404, "not_found", err)
			return
		}
		if err != nil {
			fail(w, 500, "hold_failed", err)
			return
		}
		writeJSON(w, 200, item)
	})
	m.HandleFunc("DELETE /v1/outbox/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := e.DiscardOutbox(r.PathValue("id")); err != nil {
			if errors.Is(err, engine.ErrOutboxNotFound) {
				fail(w, 404, "not_found", err)
				return
			}
			fail(w, 500, "discard_failed", err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
}
