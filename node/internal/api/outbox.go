package api

import (
	"errors"
	"net/http"
	"slices"
	"time"

	"megamind/node/internal/engine"
)

func (s *Server) outboxRoutes(m *http.ServeMux) {
	e := s.E
	changed := or(409, "account_changed").quietly()
	unknown := on(engine.ErrOutboxNotFound, 404, "not_found")
	// Draft IDs are immutable and unique across accounts. Never accept a draft
	// from a different identity, even if a stale desktop still knows its ID.
	scoped := func(pattern string, next http.HandlerFunc) {
		checked := companyWrite(func(w http.ResponseWriter, r *http.Request) {
			view, err := e.AccountOutbox(account(r))
			id := r.PathValue("id")
			if err != nil {
				answer(w, nil, err, changed)
			} else if id != "" && !slices.ContainsFunc(view.Items, func(item engine.OutboxItem) bool { return item.ID == id }) {
				answer(w, nil, engine.ErrOutboxNotFound, unknown)
			} else {
				next(w, r)
			}
		})
		m.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if len(r.Header.Values(accountHeader)) == 0 {
				next(w, r)
				return
			}
			checked(w, r)
		})
	}
	scoped("GET /v1/outbox", ask(func(r *http.Request) (any, error) {
		if a := account(r); a != "" {
			return e.AccountOutbox(a)
		}
		return e.Outbox(), nil
	}, changed))
	type settings struct {
		Auto *bool `json:"auto"`
	}
	scoped("PUT /v1/outbox/settings", tell(looseBody, func(_ *http.Request, in settings) (any, error) {
		if in.Auto == nil {
			return nil, badRequest(nil)
		}
		return e.SetOutboxAuto(*in.Auto)
	}, or(500, "save_failed")))
	type edit struct {
		Result *string `json:"result"`
	}
	scoped("POST /v1/outbox/{id}/send", limited(30*time.Second, func(w http.ResponseWriter, r *http.Request) {
		var in edit
		if err := looseBody(w, r, &in); err != nil {
			answer(w, nil, err)
			return
		}
		reply, err := e.SendOutbox(r.Context(), r.PathValue("id"), in.Result)
		if hub, ok := errors.AsType[*engine.OutboxHubError](err); ok {
			writeJSON(w, 409, map[string]any{"error": "hub_rejected", "message": err.Error(), "hub": hub})
			return
		}
		if err != nil {
			answer(w, nil, err, unknown, or(502, "hub_unavailable"))
			return
		}
		// The hub's own bytes.
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(reply)
	}))
	scoped("POST /v1/outbox/{id}/hold", ask(func(r *http.Request) (any, error) { return e.HoldOutbox(r.PathValue("id")) }, unknown))
	scoped("DELETE /v1/outbox/{id}", ask(func(r *http.Request) (any, error) {
		return map[string]bool{"ok": true}, e.DiscardOutbox(r.PathValue("id"))
	}, unknown))
}
