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
		w.Header().Set("Cache-Control", "no-store")
		if len(r.Header.Values("Megamind-Account")) == 0 {
			writeJSON(w, 200, e.Outbox())
			return
		}
		companyWrite(func(w http.ResponseWriter, r *http.Request, account string) {
			view, err := e.AccountOutbox(account)
			if err != nil {
				fail(w, 409, "account_changed", nil)
				return
			}
			writeJSON(w, 200, view)
		})(w, r)
	})
	// Draft IDs are immutable and unique across accounts. Never accept a draft
	// from a different identity, even if a stale desktop still knows its ID.
	scoped := func(pattern string, handler http.HandlerFunc) {
		m.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if len(r.Header.Values("Megamind-Account")) == 0 {
				handler(w, r)
				return
			}
			companyWrite(func(w http.ResponseWriter, r *http.Request, account string) {
				view, err := e.AccountOutbox(account)
				if err != nil {
					fail(w, 409, "account_changed", nil)
					return
				}
				id := r.PathValue("id")
				if id == "" {
					handler(w, r)
					return
				}
				for _, item := range view.Items {
					if item.ID == id {
						handler(w, r)
						return
					}
				}
				fail(w, 404, "not_found", engine.ErrOutboxNotFound)
			})(w, r)
		})
	}
	scoped("PUT /v1/outbox/settings", func(w http.ResponseWriter, r *http.Request) {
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
	scoped("POST /v1/outbox/{id}/send", func(w http.ResponseWriter, r *http.Request) {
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
	scoped("POST /v1/outbox/{id}/hold", func(w http.ResponseWriter, r *http.Request) {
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
	scoped("DELETE /v1/outbox/{id}", func(w http.ResponseWriter, r *http.Request) {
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
