package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"megamind/node/internal/engine"
)

func sessionFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, engine.ErrSessionInput):
		fail(w, 400, "invalid_request", err)
	case errors.Is(err, engine.ErrSessionNotFound):
		fail(w, 404, "not_found", err)
	case errors.Is(err, engine.ErrSessionCapacity):
		fail(w, 429, "local_capacity", err)
	case errors.Is(err, engine.ErrLocalSecret):
		fail(w, 400, "secret_detected", err)
	case errors.Is(err, engine.ErrTaskEnded):
		fail(w, 409, "task_ended", err)
	case errors.Is(err, engine.ErrTargetBusy):
		fail(w, 409, "target_busy", err)
	case errors.Is(err, engine.ErrNotYourSession):
		// Like not_your_child: the caller may not act on that session.
		fail(w, 403, "not_your_session", err)
	default:
		fail(w, 503, "unavailable", nil)
	}
}

// Unlike the legacy decode helper, these routes require an object and EOF;
// allow up to six JSON bytes per UTF-16 code unit for transcript results.
func sessionBody(w http.ResponseWriter, r *http.Request, out any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 320<<10))
	d.DisallowUnknownFields()
	var raw json.RawMessage
	if err := d.Decode(&raw); err != nil || len(raw) == 0 || raw[0] != '{' || d.Decode(new(any)) != io.EOF {
		fail(w, 400, "invalid_request", nil)
		return false
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		fail(w, 400, "invalid_request", nil)
		return false
	}
	return true
}

func (s *Server) sessionRoutes(m *http.ServeMux) {
	e := s.E
	sessionID := func(r *http.Request) string { return strings.ToLower(r.PathValue("id")) }
	m.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		var in engine.SessionOpen
		if !sessionBody(w, r, &in) {
			return
		}
		out, err := e.OpenSession(r.Context(), in)
		if err != nil {
			sessionFailure(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	m.HandleFunc("GET /v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		out, err := e.SessionIdentity(r.Context(), sessionID(r))
		if err != nil {
			sessionFailure(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	m.HandleFunc("GET /v1/sessions/{id}/space", func(w http.ResponseWriter, r *http.Request) {
		out, err := e.SessionSpaceView(r.Context(), sessionID(r))
		if err != nil {
			sessionFailure(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	m.HandleFunc("PUT /v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in engine.SessionHeartbeat
		if !sessionBody(w, r, &in) {
			return
		}
		if err := e.HeartbeatSession(r.Context(), sessionID(r), in); err != nil {
			sessionFailure(w, err)
			return
		}
		w.WriteHeader(204)
	})
	m.HandleFunc("DELETE /v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := e.CloseSession(r.Context(), sessionID(r)); err != nil {
			sessionFailure(w, err)
			return
		}
		w.WriteHeader(204)
	})
	// What a session's Agent said when it stopped, for the session that
	// opened it with a task (engine/session_results.go).
	m.HandleFunc("POST /v1/sessions/{id}/result", func(w http.ResponseWriter, r *http.Request) {
		var in engine.SessionResult
		if !sessionBody(w, r, &in) {
			return
		}
		if err := e.ReportResult(r.Context(), sessionID(r), in); err != nil {
			sessionFailure(w, err)
			return
		}
		w.WriteHeader(204)
	})
	m.HandleFunc("GET /v1/sessions/{id}/tasks", func(w http.ResponseWriter, r *http.Request) {
		out, err := e.SessionTasks(r.Context(), sessionID(r))
		if err != nil {
			sessionFailure(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"items": out})
	})
	m.HandleFunc("GET /v1/sessions/{id}/context/static", func(w http.ResponseWriter, r *http.Request) {
		out, err := e.SessionStatic(r.Context(), sessionID(r))
		if err != nil {
			sessionFailure(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	m.HandleFunc("GET /v1/sessions/{id}/context/delta", func(w http.ResponseWriter, r *http.Request) {
		out, changed, err := e.SessionDelta(r.Context(), sessionID(r), r.URL.Query().Get("since"))
		if err != nil {
			sessionFailure(w, err)
			return
		}
		if !changed {
			w.WriteHeader(204)
			return
		}
		writeJSON(w, 200, out)
	})
	m.HandleFunc("GET /v1/local/sessions", func(w http.ResponseWriter, r *http.Request) {
		// ?from_session_id= reads the list as that session: sessions of
		// another account carry other_account.
		if viewer := r.URL.Query().Get("from_session_id"); viewer != "" {
			out, err := e.LocalSessionListFor(r.Context(), viewer)
			if err != nil {
				sessionFailure(w, err)
				return
			}
			writeJSON(w, 200, out)
			return
		}
		writeJSON(w, 200, e.LocalSessionList())
	})
	// The person closes a session (Desktop close button, stop_session): its
	// Desk terminal, or the headless Agent mm started.
	m.HandleFunc("POST /v1/local/sessions/{id}/close", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			From string `json:"from_session_id"`
		}
		if r.ContentLength != 0 && !sessionBody(w, r, &in) {
			return
		}
		out, err := e.CloseLocalSession(r.Context(), sessionID(r), in.From)
		if errors.Is(err, engine.ErrNotClosable) {
			fail(w, 409, "not_closable", err)
			return
		}
		if errors.Is(err, engine.ErrNotYourChild) {
			fail(w, 403, "not_your_child", err)
			return
		}
		if err != nil {
			sessionFailure(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	// Bring a background (headless) session to a tab: mm stops it and returns
	// the command that resumes it.
	m.HandleFunc("POST /v1/local/sessions/{id}/surface", func(w http.ResponseWriter, r *http.Request) {
		out, err := e.SurfaceLocalSession(r.Context(), sessionID(r))
		if errors.Is(err, engine.ErrNotClosable) {
			fail(w, 409, "not_background", err)
			return
		}
		if err != nil {
			sessionFailure(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	m.HandleFunc("POST /v1/sessions/attach", func(w http.ResponseWriter, r *http.Request) {
		var in engine.SessionAttach
		if !sessionBody(w, r, &in) {
			return
		}
		out, err := e.AttachSession(r.Context(), in)
		if err != nil {
			sessionFailure(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	m.HandleFunc("GET /v1/sessions/{id}/deliveries", func(w http.ResponseWriter, r *http.Request) {
		wait := 0
		if v := r.URL.Query().Get("wait_s"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || n > 25 {
				fail(w, 400, "invalid_request", nil)
				return
			}
			wait = n
		}
		out, err := e.Deliver(r.Context(), sessionID(r), time.Duration(wait)*time.Second, r.URL.Query().Get("waiter") == "1", r.URL.Query().Get("notices") == "1")
		if errors.Is(err, engine.ErrDeliverySuperseded) {
			fail(w, 409, "superseded", err)
			return
		}
		if err != nil {
			sessionFailure(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	m.HandleFunc("POST /v1/sessions/{id}/deliveries/ack", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Token string `json:"token"`
		}
		if !sessionBody(w, r, &in) {
			return
		}
		if err := e.AckDelivery(r.Context(), sessionID(r), in.Token); err != nil {
			sessionFailure(w, err)
			return
		}
		w.WriteHeader(204)
	})
	m.HandleFunc("POST /v1/local/sessions/start", func(w http.ResponseWriter, r *http.Request) {
		var in engine.LocalStart
		if !sessionBody(w, r, &in) {
			return
		}
		out, err := e.StartLocalSession(r.Context(), in)
		var code *engine.LocalStartError
		switch {
		case err == nil:
			writeJSON(w, 200, out)
		case errors.Is(err, engine.ErrLocalStartFolder):
			fail(w, 400, "invalid_cwd", err)
		case errors.Is(err, engine.ErrLocalStartHarness):
			fail(w, 400, "unsupported_harness", err)
		case errors.Is(err, engine.ErrLocalStartLauncher):
			fail(w, 503, "unsupported", err)
		case errors.As(err, &code):
			fail(w, 409, code.Code, err)
		default:
			sessionFailure(w, err)
		}
	})
	m.HandleFunc("POST /v1/local/messages", func(w http.ResponseWriter, r *http.Request) {
		var in engine.LocalSend
		if !sessionBody(w, r, &in) {
			return
		}
		in.From, in.To = strings.ToLower(in.From), strings.ToLower(in.To)
		out, err := e.SendLocal(r.Context(), in)
		if err != nil {
			sessionFailure(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	m.HandleFunc("GET /v1/sessions/{id}/inbox", func(w http.ResponseWriter, r *http.Request) {
		wait := 0
		if raw := r.URL.Query().Get("wait_s"); raw != "" {
			value, err := strconv.Atoi(raw)
			if err != nil || value < 0 || value > 25 {
				sessionFailure(w, engine.ErrSessionInput)
				return
			}
			wait = value
		}
		out, err := e.LocalInbox(r.Context(), sessionID(r), r.URL.Query().Get("cursor"), time.Duration(wait)*time.Second)
		if err != nil {
			sessionFailure(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	m.HandleFunc("POST /v1/sessions/{id}/inbox/ack", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Cursor *string `json:"cursor"`
		}
		if !sessionBody(w, r, &in) {
			return
		}
		if in.Cursor == nil {
			sessionFailure(w, engine.ErrSessionInput)
			return
		}
		if err := e.AckLocal(r.Context(), sessionID(r), *in.Cursor); err != nil {
			sessionFailure(w, err)
			return
		}
		w.WriteHeader(204)
	})
	m.HandleFunc("PUT /v1/sessions/{id}/transcript", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Turns []engine.TranscriptTurn `json:"turns"`
		}
		if !sessionBody(w, r, &in) {
			return
		}
		if err := e.PublishTranscript(r.Context(), sessionID(r), in.Turns); err != nil {
			sessionFailure(w, err)
			return
		}
		w.WriteHeader(204)
	})
	m.HandleFunc("POST /v1/local/transcript", func(w http.ResponseWriter, r *http.Request) {
		var in engine.LocalTranscriptRequest
		if !sessionBody(w, r, &in) {
			return
		}
		in.From, in.To = strings.ToLower(in.From), strings.ToLower(in.To)
		out, err := e.LocalTranscript(r.Context(), in)
		if err != nil {
			sessionFailure(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	m.HandleFunc("POST /v1/local/transcript/{req}/result", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Text *string `json:"text"`
		}
		if !sessionBody(w, r, &in) {
			return
		}
		if in.Text == nil {
			sessionFailure(w, engine.ErrSessionInput)
			return
		}
		e.CompleteLocalTranscript(r.PathValue("req"), *in.Text)
		w.WriteHeader(204)
	})
}
