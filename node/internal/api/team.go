package api

import (
	"errors"
	"net/http"
	"time"

	"megamind/node/internal/engine"
	"megamind/node/internal/mcp"
)

// team serves the token of a team's session: its own session and the tools of
// its own company. Everything else of this API is the person's.
func (s *Server) team(w http.ResponseWriter, r *http.Request, team engine.TeamSession, person http.Handler) {
	path := r.URL.Path
	own := "/v1/sessions/" + team.Session
	switch {
	case path == "/mcp":
		// A run reserves its session id before the open succeeds. The routes below
		// still answer as for anybody: after a restart of mm the 404 of a session
		// that is not open yet makes its Agent open it again.
		session := team.Session
		if id, err := s.E.SessionIdentity(r.Context(), session); err != nil || id.Company != team.Company {
			session = ""
		}
		(&mcp.Team{Company: team.Company, Session: session, Run: team.Run, Review: team.Kind == "review", Hub: s.E.MCPHub, Act: teamActs{s.E, team.Command}}).ServeHTTP(w, r)
	case path == "/v1/status" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]any{"features": []string{engine.SessionResultsFeature}, "version": engine.Version})
	case path == "/v1/sessions" && r.Method == http.MethodPost:
		var in engine.SessionOpen
		if err := sessionBody(w, r, &in); err != nil {
			answer(w, nil, err)
			return
		}
		out, err := s.E.OpenTeamSession(r.Context(), team, in)
		if err != nil {
			answer(w, nil, err, append([]refusal{on(engine.ErrTeamSession, 403, "forbidden")}, sessionRefusals...)...)
			return
		}
		writeJSON(w, 200, out)
	case team.Session != "" && path == own+"/result" && r.Method == http.MethodPost:
		var in engine.SessionResult
		if err := sessionBody(w, r, &in); err != nil {
			answer(w, nil, err)
			return
		}
		if in.Outcome == "ended" || in.Outcome == "interrupted" || in.Outcome == "error" {
			s.E.TeamTurn(team.Command, in)
		}
		w.WriteHeader(204)
	case team.Session != "" && (path == own || path == own+"/deliveries" || path == own+"/deliveries/ack" || path == own+"/transcript"):
		person.ServeHTTP(w, r)
	default:
		fail(w, 403, "forbidden", nil)
	}
}

// teamActs is what a session asks of mm itself.
type teamActs struct {
	e       *engine.Engine
	command string
}

func teamRefusal(err error) (code, message string) {
	var refused *engine.TeamError
	switch {
	case err == nil:
		return "", ""
	case errors.As(err, &refused):
		return refused.Code, refused.Message
	}
	return "unavailable", "mm could not do this now. Try again."
}

func (a teamActs) Report(r *http.Request, status, result string) (string, string) {
	return teamRefusal(a.e.TeamReport(r.Context(), a.command, status, result))
}

func (a teamActs) Approve(r *http.Request, title, why, command string) (map[string]any, string, string) {
	out, err := a.e.TeamApproval(r.Context(), a.command, title, why, command)
	code, message := teamRefusal(err)
	return out, code, message
}

// teamRoutes are the person's: mm teams and mm teams stop.
func (s *Server) teamRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /v1/teams", func(w http.ResponseWriter, r *http.Request) {
		teams, failed := s.E.Teams(r.Context())
		writeJSON(w, 200, map[string]any{"companies": teams, "failed": failed})
	})
	m.HandleFunc("POST /v1/teams/stop", func(w http.ResponseWriter, r *http.Request) {
		// The person who stops them may close the window: it still finishes.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute))
		sessions, failed := s.E.TeamsStop(s.Context)
		writeJSON(w, 200, map[string]any{"sessions": sessions, "failed": failed})
	})
}
