package api

import (
	"errors"
	"net/http"

	"megamind/node/internal/engine"
)

var onboardRefusals = []refusal{
	on(engine.ErrOnboardNotFound, 404, "not_found"),
	on(engine.ErrOnboardStale, 409, "plan_stale"),
	on(engine.ErrOnboardRequest, 400, "invalid_request"),
	or(502, "onboard_failed"),
}

func (s *Server) onboardRoutes(m *http.ServeMux) {
	type scanRoots struct {
		Roots []string `json:"roots"`
	}
	m.HandleFunc("GET /v1/onboard/scan-roots", ask(func(*http.Request) (any, error) { return scanRoots{s.E.OnboardScanRoots()}, nil }))
	m.HandleFunc("PUT /v1/onboard/scan-roots", tell(looseBody, func(_ *http.Request, in scanRoots) (any, error) {
		if in.Roots == nil {
			return nil, badRequest(errors.New("roots must be an array"))
		}
		roots, err := s.E.SetOnboardScanRoots(in.Roots)
		return scanRoots{roots}, err
	}, onboardRefusals...))
	m.HandleFunc("GET /v1/onboard/plan", ask(func(r *http.Request) (any, error) {
		plan := s.E.OnboardPlan
		if r.URL.Query().Get("dry_run") == "true" {
			plan = s.E.OnboardDryRun
		}
		return plan(r.Context(), r.URL.Query().Get("company"))
	}, onboardRefusals...))
	m.HandleFunc("POST /v1/onboard/apply", tell(looseBody, func(r *http.Request, in engine.OnboardSelection) (any, error) {
		if in.PlanID == "" {
			return nil, badRequest(errors.New("plan_id is required"))
		}
		return s.E.OnboardApply(r.Context(), in)
	}, onboardRefusals...))
	type planID struct {
		PlanID string `json:"plan_id"`
	}
	m.HandleFunc("POST /v1/onboard/undo", tell(looseBody, func(_ *http.Request, in planID) (any, error) {
		moves, err := s.E.OnboardUndo(in.PlanID)
		return map[string][]engine.OnboardMove{"moved": moves}, err
	}, onboardRefusals...))
}
