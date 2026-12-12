package api

import (
	"errors"
	"net/http"

	"megamind/node/internal/engine"
	"megamind/node/internal/mcp"
)

func onboardError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, engine.ErrOnboardNotFound):
		fail(w, 404, "not_found", err)
	case errors.Is(err, engine.ErrOnboardStale):
		fail(w, 409, "plan_stale", err)
	case errors.Is(err, engine.ErrOnboardRequest):
		fail(w, 400, "invalid_request", err)
	default:
		fail(w, 502, "onboard_failed", err)
	}
}

func (s *Server) onboardRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /v1/onboard/scan-roots", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string][]string{"roots": s.E.OnboardScanRoots()})
	})
	m.HandleFunc("PUT /v1/onboard/scan-roots", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Roots []string `json:"roots"`
		}
		if err := decode(r, &in); err != nil {
			fail(w, 400, "invalid_request", err)
			return
		}
		if in.Roots == nil {
			fail(w, 400, "invalid_request", errors.New("roots must be an array"))
			return
		}
		roots, err := s.E.SetOnboardScanRoots(in.Roots)
		if err != nil {
			onboardError(w, err)
			return
		}
		writeJSON(w, 200, map[string][]string{"roots": roots})
	})
	m.HandleFunc("GET /v1/onboard/plan", func(w http.ResponseWriter, r *http.Request) {
		plan := s.E.OnboardPlan
		if r.URL.Query().Get("dry_run") == "true" {
			plan = s.E.OnboardDryRun
		}
		p, err := plan(r.Context(), r.URL.Query().Get("company"))
		if err != nil {
			onboardError(w, err)
			return
		}
		writeJSON(w, 200, p)
	})
	m.HandleFunc("POST /v1/onboard/approve", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			PlanID string `json:"plan_id"`
		}
		if err := decode(r, &in); err != nil {
			fail(w, 400, "invalid_request", err)
			return
		}
		tok, err := mcp.IssueApproval(s.Layout.State, in.PlanID)
		if err != nil {
			fail(w, 400, "invalid_request", err)
			return
		}
		writeJSON(w, 200, map[string]string{"plan_id": in.PlanID, "approval_token": tok})
	})
	m.HandleFunc("POST /v1/onboard/apply", func(w http.ResponseWriter, r *http.Request) {
		var in engine.OnboardSelection
		if err := decode(r, &in); err != nil {
			fail(w, 400, "invalid_request", err)
			return
		}
		if in.PlanID == "" {
			fail(w, 400, "invalid_request", errors.New("plan_id is required"))
			return
		}
		out, err := s.E.OnboardApply(r.Context(), in)
		if err != nil {
			onboardError(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	m.HandleFunc("POST /v1/onboard/undo", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			PlanID string `json:"plan_id"`
		}
		if err := decode(r, &in); err != nil {
			fail(w, 400, "invalid_request", err)
			return
		}
		moves, err := s.E.OnboardUndo(in.PlanID)
		if err != nil {
			onboardError(w, err)
			return
		}
		writeJSON(w, 200, map[string][]engine.OnboardMove{"moved": moves})
	})
}
