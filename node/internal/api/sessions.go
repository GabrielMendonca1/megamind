package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"megamind/node/internal/engine"
)

var sessionRefusals = []refusal{
	on(engine.ErrSessionInput, 400, "invalid_request"),
	on(engine.ErrSessionNotFound, 404, "not_found"),
	on(engine.ErrSessionCapacity, 429, "local_capacity"),
	on(engine.ErrLocalSecret, 400, "secret_detected"),
	on(engine.ErrTaskEnded, 409, "task_ended"),
	on(engine.ErrTargetBusy, 409, "target_busy"),
	// Like not_your_child: the caller may not act on that session.
	on(engine.ErrNotYourSession, 403, "not_your_session"),
	on(engine.ErrNotYourChild, 403, "not_your_child"),
	on(engine.ErrNotClosable, 409, "not_closable"),
	on(engine.ErrDeliverySuperseded, 409, "superseded"),
}

// startRefusals are for start_session only: a message that finds its session
// ended, and cannot open another, answers unavailable.
var startRefusals = append([]refusal{
	on(engine.ErrLocalStartFolder, 400, "invalid_cwd"),
	on(engine.ErrLocalStartHarness, 400, "unsupported_harness"),
	on(engine.ErrLocalStartLauncher, 503, "unsupported"),
}, sessionRefusals...)

func sessionID(r *http.Request) string { return strings.ToLower(r.PathValue("id")) }

// waitSeconds reads ?wait_s=, at most 25.
func waitSeconds(r *http.Request) (time.Duration, bool) {
	v := r.URL.Query().Get("wait_s")
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	return time.Duration(n) * time.Second, err == nil && n >= 0 && n <= 25
}

func (s *Server) sessionRoutes(m *http.ServeMux) {
	e := s.E
	get := func(pattern string, f routeFunc) { m.HandleFunc(pattern, ask(f, sessionRefusals...)) }
	m.HandleFunc("POST /v1/sessions", tell(sessionBody, func(r *http.Request, in engine.SessionOpen) (any, error) {
		return e.OpenSession(r.Context(), in)
	}, sessionRefusals...))
	m.HandleFunc("POST /v1/sessions/attach", tell(sessionBody, func(r *http.Request, in engine.SessionAttach) (any, error) {
		return e.AttachSession(r.Context(), in)
	}, sessionRefusals...))
	get("GET /v1/sessions/{id}", func(r *http.Request) (any, error) { return e.SessionIdentity(r.Context(), sessionID(r)) })
	get("GET /v1/sessions/{id}/space", func(r *http.Request) (any, error) { return e.SessionSpaceView(r.Context(), sessionID(r)) })
	m.HandleFunc("PUT /v1/sessions/{id}", tell(sessionBody, func(r *http.Request, in engine.SessionHeartbeat) (any, error) {
		return nil, e.HeartbeatSession(r.Context(), sessionID(r), in)
	}, sessionRefusals...))
	get("DELETE /v1/sessions/{id}", func(r *http.Request) (any, error) { return nil, e.CloseSession(r.Context(), sessionID(r)) })
	// What a session's Agent said when it stopped, for the session that
	// opened it with a task (engine/session_results.go).
	m.HandleFunc("POST /v1/sessions/{id}/result", tell(sessionBody, func(r *http.Request, in engine.SessionResult) (any, error) {
		return nil, e.ReportResult(r.Context(), sessionID(r), in)
	}, sessionRefusals...))
	get("GET /v1/sessions/{id}/tasks", func(r *http.Request) (any, error) {
		out, err := e.SessionTasks(r.Context(), sessionID(r))
		return map[string]any{"items": out}, err
	})
	get("GET /v1/sessions/{id}/context/static", func(r *http.Request) (any, error) { return e.SessionStatic(r.Context(), sessionID(r)) })
	get("GET /v1/sessions/{id}/context/delta", func(r *http.Request) (any, error) {
		out, changed, err := e.SessionDelta(r.Context(), sessionID(r), r.URL.Query().Get("since"))
		if err != nil || !changed {
			return nil, err
		}
		return out, nil
	})
	get("GET /v1/local/sessions", func(r *http.Request) (any, error) {
		// ?from_session_id= reads the list as that session: sessions of
		// another account carry other_account.
		if viewer := r.URL.Query().Get("from_session_id"); viewer != "" {
			return e.LocalSessionListFor(r.Context(), viewer)
		}
		return e.LocalSessionList(), nil
	})
	// The person closes a session (Desktop close button, stop_session): its
	// Desk terminal, or the headless Agent mm started.
	type closing struct {
		From string `json:"from_session_id"`
	}
	optional := func(w http.ResponseWriter, r *http.Request, v any) error {
		if r.ContentLength == 0 {
			return nil
		}
		return sessionBody(w, r, v)
	}
	m.HandleFunc("POST /v1/local/sessions/{id}/close", tell(optional, func(r *http.Request, in closing) (any, error) {
		return e.CloseLocalSession(r.Context(), sessionID(r), in.From)
	}, sessionRefusals...))
	// Bring a background (headless) session to a tab: mm stops it and returns
	// the command that resumes it.
	get("POST /v1/local/sessions/{id}/surface", func(r *http.Request) (any, error) {
		out, err := e.SurfaceLocalSession(r.Context(), sessionID(r))
		if errors.Is(err, engine.ErrNotClosable) {
			err = refused{409, "not_background", err}
		}
		return out, err
	})
	get("GET /v1/sessions/{id}/deliveries", func(r *http.Request) (any, error) {
		wait, ok := waitSeconds(r)
		if !ok {
			return nil, badRequest(nil)
		}
		q := r.URL.Query()
		return e.Deliver(r.Context(), sessionID(r), wait, q.Get("waiter") == "1", q.Get("notices") == "1")
	})
	type receipt struct {
		Token string `json:"token"`
	}
	m.HandleFunc("POST /v1/sessions/{id}/deliveries/ack", tell(sessionBody, func(r *http.Request, in receipt) (any, error) {
		return nil, e.AckDelivery(r.Context(), sessionID(r), in.Token)
	}, sessionRefusals...))
	m.HandleFunc("POST /v1/local/sessions/start", tell(sessionBody, func(r *http.Request, in engine.LocalStart) (any, error) {
		out, err := e.StartLocalSession(r.Context(), in)
		var code *engine.LocalStartError
		if errors.As(err, &code) {
			err = refused{409, code.Code, err}
		}
		return out, err
	}, startRefusals...))
	m.HandleFunc("POST /v1/local/messages", tell(sessionBody, func(r *http.Request, in engine.LocalSend) (any, error) {
		in.From, in.To = strings.ToLower(in.From), strings.ToLower(in.To)
		return e.SendLocal(r.Context(), in)
	}, sessionRefusals...))
	get("GET /v1/sessions/{id}/inbox", func(r *http.Request) (any, error) {
		wait, ok := waitSeconds(r)
		if !ok {
			return nil, engine.ErrSessionInput
		}
		return e.LocalInbox(r.Context(), sessionID(r), r.URL.Query().Get("cursor"), wait)
	})
	type page struct {
		Cursor *string `json:"cursor"`
	}
	m.HandleFunc("POST /v1/sessions/{id}/inbox/ack", tell(sessionBody, func(r *http.Request, in page) (any, error) {
		if in.Cursor == nil {
			return nil, engine.ErrSessionInput
		}
		return nil, e.AckLocal(r.Context(), sessionID(r), *in.Cursor)
	}, sessionRefusals...))
	type transcript struct {
		Turns []engine.TranscriptTurn `json:"turns"`
	}
	m.HandleFunc("PUT /v1/sessions/{id}/transcript", tell(sessionBody, func(r *http.Request, in transcript) (any, error) {
		return nil, e.PublishTranscript(r.Context(), sessionID(r), in.Turns)
	}, sessionRefusals...))
	m.HandleFunc("POST /v1/local/transcript", tell(sessionBody, func(r *http.Request, in engine.LocalTranscriptRequest) (any, error) {
		in.From, in.To = strings.ToLower(in.From), strings.ToLower(in.To)
		return e.LocalTranscript(r.Context(), in)
	}, sessionRefusals...))
	type transcriptText struct {
		Text *string `json:"text"`
	}
	m.HandleFunc("POST /v1/local/transcript/{req}/result", tell(sessionBody, func(r *http.Request, in transcriptText) (any, error) {
		if in.Text == nil {
			return nil, engine.ErrSessionInput
		}
		e.CompleteLocalTranscript(r.PathValue("req"), *in.Text)
		return nil, nil
	}, sessionRefusals...))
}
