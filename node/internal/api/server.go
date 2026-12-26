// Package api is mm's local API for the App and the CLI: HTTP on
// 127.0.0.1 with a random port and a bearer token, both published in
// <root>/mm/api.json (0600). See node/README.md for the routes.
package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"megamind/node/internal/engine"
	"megamind/node/internal/fsx"
	"megamind/node/internal/mcp"
	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
)

// Endpoint is the content of api.json.
type Endpoint struct {
	URL     string `json:"url"`
	Token   string `json:"token"`
	PID     int    `json:"pid"`
	Version string `json:"version"`
}

// Server serves the local API for one engine.
type Server struct {
	E        *engine.Engine
	Layout   paths.Layout
	endpoint Endpoint
	host     string
	srv      *http.Server
	ln       net.Listener
	// Context bounds long operations started through the API.
	Context context.Context
	// Stop asks the daemon to exit (POST /v1/shutdown); nil refuses it.
	Stop func()
	// Update checks for a newer mm and installs it (POST /v1/update, from
	// mm update); nil refuses it.
	Update func(ctx context.Context) (any, error)
	// writes counts local calls that change something, still running.
	writes atomic.Int64
}

// Requests is the number of running local API calls other than GET: a
// restart would cut them (update.SafeToRestart).
func (s *Server) Requests() int { return int(s.writes.Load()) }

// AliasFile keeps the hits per old MCP tool name (mcp.AliasReport).
func AliasFile(l paths.Layout) string { return filepath.Join(l.State, "mcp_alias_hits.json") }

// Listen binds 127.0.0.1:0, writes api.json and returns the endpoint.
func (s *Server) Listen() (Endpoint, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return Endpoint{}, err
	}
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return Endpoint{}, err
	}
	s.ln, s.host = ln, ln.Addr().String()
	s.endpoint = Endpoint{URL: "http://" + s.host, Token: base64.RawURLEncoding.EncodeToString(b[:]), PID: os.Getpid(), Version: engine.Version}
	if err := fsx.ProtectDir(s.Layout.State); err != nil {
		return Endpoint{}, err
	}
	data, _ := json.Marshal(s.endpoint)
	if err := fsx.WriteFile(s.Layout.APIFile(), data); err != nil {
		return Endpoint{}, err
	}
	s.E.TeamEndpoint(s.endpoint.URL)
	if s.Context == nil {
		s.Context = context.Background()
	}
	base := s.Context
	s.srv = &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, BaseContext: func(net.Listener) context.Context { return base }}
	return s.endpoint, nil
}

// Serve runs until Shutdown.
func (s *Server) Serve() error {
	err := s.srv.Serve(s.ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// removeEndpoint deletes api.json if it is still ours.
func (s *Server) removeEndpoint() {
	if data, err := os.ReadFile(s.Layout.APIFile()); err == nil {
		var cur Endpoint
		if json.Unmarshal(data, &cur) == nil && cur.Token == s.endpoint.Token {
			_ = fsx.Remove(s.Layout.APIFile())
		}
	}
}

// Shutdown stops the server and removes api.json if it is still ours.
func (s *Server) Shutdown(ctx context.Context) {
	s.removeEndpoint()
	if s.srv != nil {
		_ = s.srv.Shutdown(ctx)
	}
}

type apiError struct {
	Error   string `json:"error"`
	Message string `json:"message,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, code string, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	writeJSON(w, status, apiError{Error: code, Message: msg})
}

// guard authenticates every request: exact Host (DNS rebinding), no
// browser Origin, and the bearer from api.json.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reject := func(status int, code string) {
			if isHubProxyPath(r.URL.Path) {
				proxyFail(w, status, code)
				return
			}
			fail(w, status, code, nil)
		}
		if r.Host != s.host {
			reject(http.StatusForbidden, "bad_host")
			return
		}
		if _, present := r.Header["Origin"]; present {
			reject(http.StatusForbidden, "browser_origin")
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if team, live := s.E.TeamByToken(token); ok && live {
			s.team(w, r, team, next)
			return
		}
		if !ok || subtle.ConstantTimeCompare([]byte(token), []byte(s.endpoint.Token)) != 1 {
			reject(http.StatusUnauthorized, "unauthenticated")
			return
		}
		if r.Method != http.MethodGet && r.URL.Path != "/v1/update" && r.URL.Path != "/v1/shutdown" {
			s.writes.Add(1)
			defer s.writes.Add(-1)
		}
		next.ServeHTTP(w, r)
	})
}

// companyWrite requires an account before decoding the payload. The engine
// checks that it is still active under the operation lock, not at this boundary.
func companyWrite(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		accounts := r.Header.Values("Megamind-Account")
		switch {
		case len(accounts) == 0 || (len(accounts) == 1 && accounts[0] == ""):
			fail(w, 400, "account_required", engine.ErrAccountRequired)
		case len(accounts) != 1:
			fail(w, 400, "invalid_request", errors.New("send exactly one Megamind-Account header"))
		default:
			next(w, r, accounts[0])
		}
	}
}

func failCompanyWrite(w http.ResponseWriter, fallback string, err error) {
	if errors.Is(err, engine.ErrAccountChanged) {
		fail(w, 409, "account_changed", err)
	} else {
		fail(w, 400, fallback, err)
	}
}

func decode(r *http.Request, v any) error {
	if r.ContentLength == 0 {
		return nil
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// Handler returns the authenticated mux.
func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	s.sessionRoutes(m)
	s.personRoutes(m)
	s.outboxRoutes(m)
	s.usageRoutes(m)
	s.teamRoutes(m)
	e := s.E
	m.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, e.Status())
	})
	m.HandleFunc("GET /v1/integrations/agents", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		out, err := e.Agents(ctx)
		if err != nil {
			if remote.HTTPStatus(err) == http.StatusNotFound {
				err = errors.New("the server is older than this mm")
			}
			fail(w, 502, "agents_unavailable", err)
			return
		}
		writeJSON(w, 200, out)
	})
	m.HandleFunc("DELETE /v1/integrations/agents/{id}", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if err := e.AgentDisconnect(ctx, r.URL.Query().Get("server"), r.PathValue("id")); err != nil {
			status := 502
			if remote.HTTPStatus(err) == http.StatusNotFound {
				status = 404
			}
			fail(w, status, "agent_not_disconnected", err)
			return
		}
		w.WriteHeader(204)
	})
	enrolled := func() []string {
		var slugs []string
		for _, company := range e.Companies() {
			if company.Enrolled {
				slugs = append(slugs, company.Slug)
			}
		}
		return slugs
	}
	m.HandleFunc("GET /v1/skills", func(w http.ResponseWriter, r *http.Request) {
		out, err := e.Skills(r.Context(), "skills/list", "", enrolled())
		if err != nil || out.Error != nil {
			fail(w, 502, "skills_unavailable", err)
			return
		}
		writeJSON(w, 200, out.Result)
	})
	m.HandleFunc("PUT /v1/skills/{company}/{skill}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Files map[string][]byte `json:"files"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&in); err != nil || in.Files == nil {
			fail(w, 400, "invalid_request", err)
			return
		}
		if err := e.SkillWrite(r.Context(), r.PathValue("company"), r.PathValue("skill"), in.Files); err != nil {
			fail(w, 502, "skill_not_published", err)
			return
		}
		w.WriteHeader(204)
	})
	m.HandleFunc("DELETE /v1/skills/{company}/{skill}", func(w http.ResponseWriter, r *http.Request) {
		if err := e.SkillWrite(r.Context(), r.PathValue("company"), r.PathValue("skill"), nil); err != nil {
			fail(w, 502, "skill_not_removed", err)
			return
		}
		w.WriteHeader(204)
	})
	mcpServer := &mcp.Server{
		Local:     mcp.Endpoint{URL: s.endpoint.URL, Token: s.endpoint.Token},
		Companies: enrolled,
		Hub:       e.MCPHub,
		Skills:    e.Skills,
		Audit:     e.Audit,
		AliasFile: AliasFile(s.Layout),
	}
	m.Handle("/mcp", mcpServer)
	m.HandleFunc("GET /v1/mcp/aliases", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, mcpServer.AliasReport())
	})
	m.HandleFunc("POST /v1/account/login", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			OpenBrowser *bool  `json:"open_browser"`
			Site        string `json:"site"`
		}
		if err := decode(r, &in); err != nil {
			fail(w, 400, "invalid_request", err)
			return
		}
		open := in.OpenBrowser == nil || *in.OpenBrowser
		url, _, err := e.StartLogin(s.Context, in.Site, open)
		if err != nil {
			fail(w, 409, "login_failed", err)
			return
		}
		writeJSON(w, 202, map[string]string{"authorize_url": url})
	})
	m.HandleFunc("POST /v1/account/logout", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Site string `json:"site"`
		}
		if err := decode(r, &in); err != nil {
			fail(w, 400, "invalid_request", err)
			return
		}
		if err := e.Logout(r.Context(), in.Site); errors.Is(err, engine.ErrUnknownServer) {
			fail(w, 404, "unknown_server", err)
			return
		} else if err != nil {
			fail(w, 500, "logout_failed", err)
			return
		}
		writeJSON(w, 200, e.Status())
	})
	m.HandleFunc("PUT /v1/account/home", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Site *string `json:"site"` // "" is no server
		}
		if err := decode(r, &in); err != nil || in.Site == nil {
			fail(w, 400, "invalid_request", err)
			return
		}
		if err := e.SetHome(r.Context(), *in.Site); errors.Is(err, engine.ErrUnknownServer) {
			fail(w, 404, "unknown_server", err)
			return
		} else if err != nil {
			fail(w, 500, "home_failed", err)
			return
		}
		writeJSON(w, 200, e.Status())
	})
	m.HandleFunc("POST /v1/sync", func(w http.ResponseWriter, r *http.Request) {
		if err := e.SyncNow(r.Context()); err != nil {
			fail(w, 502, "sync_failed", err)
			return
		}
		writeJSON(w, 200, e.Companies())
	})
	m.HandleFunc("GET /v1/companies", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, e.Companies()) })
	m.HandleFunc("PUT /v1/companies/{slug}/prefs", companyWrite(func(w http.ResponseWriter, r *http.Request, account string) {
		var in engine.PrefsChange
		if err := decode(r, &in); err != nil {
			fail(w, 400, "invalid_request", err)
			return
		}
		companies, err := e.SetPrefs(r.Context(), account, r.PathValue("slug"), in)
		if err != nil {
			failCompanyWrite(w, "prefs_failed", err)
			return
		}
		writeJSON(w, 200, companies)
	}))
	m.HandleFunc("POST /v1/companies/{slug}/rotate", func(w http.ResponseWriter, r *http.Request) {
		if err := e.Rotate(r.Context(), r.PathValue("slug")); err != nil {
			fail(w, 502, "rotate_failed", err)
			return
		}
		writeJSON(w, 200, map[string]bool{"rotated": true})
	})
	m.HandleFunc("GET /v1/companies/{slug}/projects", func(w http.ResponseWriter, r *http.Request) {
		projects, err := e.Projects(r.Context(), r.PathValue("slug"))
		if err != nil {
			fail(w, 502, "catalog_failed", err)
			return
		}
		writeJSON(w, 200, projects)
	})
	m.HandleFunc("PUT /v1/companies/{slug}/projects/{project}/folder", companyWrite(func(w http.ResponseWriter, r *http.Request, account string) {
		var in struct {
			Folder string `json:"folder"`
		}
		if err := decode(r, &in); err != nil || in.Folder == "" {
			fail(w, 400, "invalid_request", err)
			return
		}
		folder, err := e.MapProject(account, r.PathValue("slug"), r.PathValue("project"), in.Folder)
		if err != nil {
			failCompanyWrite(w, "map_failed", err)
			return
		}
		writeJSON(w, 200, map[string]string{"folder": folder})
	}))
	m.HandleFunc("DELETE /v1/companies/{slug}/projects/{project}/folder", companyWrite(func(w http.ResponseWriter, r *http.Request, account string) {
		if _, err := e.MapProject(account, r.PathValue("slug"), r.PathValue("project"), ""); err != nil {
			failCompanyWrite(w, "map_failed", err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	result := func(w http.ResponseWriter, r *http.Request) {
		var in remote.Result
		if err := decode(r, &in); err != nil {
			fail(w, 400, "invalid_request", err)
			return
		}
		if err := e.AppResult(r.PathValue("id"), in); err != nil {
			fail(w, 404, "not_found", err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
	m.HandleFunc("POST /v1/inbox-open/{id}/result", result)
	m.HandleFunc("POST /v1/device-commands/{id}/result", result)
	m.HandleFunc("GET /v1/accounts", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, e.Accounts()) })
	m.HandleFunc("POST /v1/account/switch", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Account string `json:"account"`
		}
		if err := decode(r, &in); err != nil || in.Account == "" {
			fail(w, 400, "invalid_request", err)
			return
		}
		err := e.SwitchAccount(r.Context(), in.Account)
		st := e.Status()
		switch {
		case errors.Is(err, engine.ErrUnknownAccount):
			fail(w, 404, "unknown_account", err)
		case errors.Is(err, engine.ErrSignInRequired):
			fail(w, 409, "sign_in_required", err)
		case err != nil && (st.Account == nil || st.Account.ID != in.Account):
			fail(w, 502, "switch_failed", err)
		default:
			if err != nil {
				e.Kick() // the switch holds; the daemon loop retries the sync
			}
			writeJSON(w, 200, st)
		}
	})
	m.HandleFunc("POST /v1/shutdown", func(w http.ResponseWriter, r *http.Request) {
		if s.Stop == nil {
			fail(w, 409, "not_a_daemon", nil)
			return
		}
		s.removeEndpoint()
		writeJSON(w, 202, map[string]bool{"stopping": true})
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		s.Stop()
	})
	m.HandleFunc("POST /v1/update", func(w http.ResponseWriter, r *http.Request) {
		if s.Update == nil {
			fail(w, 409, "not_a_daemon", nil)
			return
		}
		out, err := s.Update(r.Context())
		if err != nil {
			fail(w, 502, "update_failed", err)
			return
		}
		writeJSON(w, 200, out)
	})
	s.onboardRoutes(m)
	m.HandleFunc("GET /v1/events", s.events)
	return s.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check before ServeMux can canonicalize and redirect a traversal path.
		if isHubProxyPath(r.URL.Path) {
			s.hubProxy(w, r)
			return
		}
		m.ServeHTTP(w, r)
	}))
}

var handleName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// events is the SSE stream. ?handle= registers the caller as the App for
// device commands: "inbox_open" takes inbox_open frames, "operator" takes
// every other kind as device_command frames, and a kind name takes only
// that kind. Values repeat or are comma-separated. mm does not execute a
// command itself while a subscriber takes its kind.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, 500, "no_stream", nil)
		return
	}
	var handles []string
	for _, v := range r.URL.Query()["handle"] {
		for h := range strings.SplitSeq(v, ",") {
			if h = strings.TrimSpace(h); h == "" {
				continue
			}
			if !handleName.MatchString(h) || len(handles) >= 16 {
				fail(w, 400, "invalid_request", fmt.Errorf("invalid handle %q", h))
				return
			}
			handles = append(handles, h)
		}
	}
	sub := s.E.Bus.Subscribe(handles...)
	defer s.E.Bus.Unsubscribe(sub)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	status, _ := json.Marshal(s.E.Status())
	fmt.Fprintf(w, "event: status\ndata: %s\n\n", status)
	flusher.Flush()
	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
		case msg := <-sub.C:
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", msg.Kind, msg.Data)
		}
		flusher.Flush()
	}
}
