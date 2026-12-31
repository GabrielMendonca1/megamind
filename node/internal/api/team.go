package api

import (
	"context"
	"errors"
	"log"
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
		// A run reserves its session id before the open succeeds, and a call for a
		// session the server never heard of reads as the owner. One that was open
		// may go on after a restart of mm, before its Agent opens it here again.
		session := team.Session
		if !team.Opened {
			session = ""
		}
		(&mcp.Team{Company: team.Company, Session: session, Run: team.Run, Review: team.Kind == "review",
			Worker: team.Worker, Access: team.Access, Hive: team.Hive, Channels: s.E.HiveChannels(r.Context(), team), Hub: s.teamHub(session), Act: teamActs{s.E, team.Command, team.Company}}).ServeHTTP(w, r)
	case path == "/v1/status" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]any{"features": []string{engine.SessionResultsFeature}, "version": engine.Version})
	case path == "/v1/sessions" && r.Method == http.MethodPost:
		open := tell(sessionBody, func(r *http.Request, in engine.SessionOpen) (any, error) {
			return s.E.OpenTeamSession(r.Context(), team, in)
		}, teamSessionRefusals...)
		open(w, r)
	case team.Session != "" && path == own+"/result" && r.Method == http.MethodPost:
		result := tell(sessionBody, func(_ *http.Request, in engine.SessionResult) (any, error) {
			if in.Outcome == "ended" || in.Outcome == "interrupted" || in.Outcome == "error" {
				s.E.TeamTurn(team.Command, in)
			}
			return nil, nil
		})
		result(w, r)
	case team.Session != "" && (path == own || path == own+"/deliveries" || path == own+"/deliveries/ack" || path == own+"/transcript"):
		person.ServeHTTP(w, r)
	default:
		fail(w, 403, "forbidden", nil)
	}
}

var teamSessionRefusals = append([]refusal{on(engine.ErrTeamSession, 403, "forbidden")}, sessionRefusals...)

// teamHub waits for the Agent to open its session again after a restart of mm,
// which it does within some 20 seconds. A model told no may give up its work.
func (s *Server) teamHub(session string) func(context.Context, string, string, any) (mcp.Reply, error) {
	return func(ctx context.Context, slug, method string, params any) (mcp.Reply, error) {
		wait, cancel := context.WithTimeout(ctx, teamReopen)
		defer cancel()
		for session != "" && wait.Err() == nil {
			if _, err := s.E.SessionIdentity(wait, session); !errors.Is(err, engine.ErrSessionNotFound) {
				break
			}
			select {
			case <-wait.Done():
			case <-time.After(teamReopen / 100):
			}
		}
		return s.E.MCPHub(ctx, slug, method, params)
	}
}

var teamReopen = 25 * time.Second

// teamActs is what a session asks of mm itself.
type teamActs struct {
	e                *engine.Engine
	command, company string
}

func teamRefusal(err error) (code, message string) {
	if err == nil {
		return "", ""
	}
	if refused, ok := errors.AsType[*engine.TeamError](err); ok {
		return refused.Code, refused.Message
	}
	return "unavailable", "mm could not do this now. Try again."
}

func (a teamActs) Report(r *http.Request, status, result string) (string, string) {
	return teamRefusal(a.e.TeamReport(r.Context(), a.command, status, result))
}

func (a teamActs) Says(tool, text string) (string, string) {
	return teamRefusal(a.e.HiveSays(a.command, tool, text))
}

func (a teamActs) GitHub(r *http.Request, project string, issue int, commit string) (map[string]any, string, string) {
	out, err := a.e.HiveGitHub(r.Context(), a.command, project, issue, commit)
	code, message := teamRefusal(err)
	return out, code, message
}

func (a teamActs) RemoteBranch(r *http.Request, project string) string {
	return a.e.RemoteBranch(r.Context(), a.company, project)
}

func (a teamActs) ShowLanding(r *http.Request, project, id, commit, before string) {
	if err := a.e.ShowLanding(r.Context(), a.command, project, id, commit, before); err != nil {
		log.Printf("mm: hive: a person cannot see the changes of the landing %s: %v", id, err)
	}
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
