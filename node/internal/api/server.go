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
	rand.Read(b[:])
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

// accountHeader names the account a call is for.
const accountHeader = "Megamind-Account"

func account(r *http.Request) string { return r.Header.Get(accountHeader) }

// companyWrite requires an account before the payload is decoded. The engine
// checks that it is still active under the operation lock, not at this boundary.
func companyWrite(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		accounts := r.Header.Values(accountHeader)
		switch {
		case len(accounts) == 0 || (len(accounts) == 1 && accounts[0] == ""):
			fail(w, 400, "account_required", engine.ErrAccountRequired)
		case len(accounts) != 1:
			answer(w, nil, badRequest(errors.New("send exactly one Megamind-Account header")))
		default:
			next(w, r)
		}
	}
}

// Handler returns the authenticated mux.
func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	s.sessionRoutes(m)
	s.personRoutes(m)
	s.outboxRoutes(m)
	s.usageRoutes(m)
	s.teamRoutes(m)
	s.hiveRoutes(m)
	s.accountRoutes(m)
	s.companyRoutes(m)
	s.skillRoutes(m)
	s.daemonRoutes(m)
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

type siteBody struct {
	Site string `json:"site"`
}

func (s *Server) accountRoutes(m *http.ServeMux) {
	e := s.E
	m.HandleFunc("GET /v1/status", ask(func(*http.Request) (any, error) { return e.Status(), nil }))
	m.HandleFunc("GET /v1/accounts", ask(func(*http.Request) (any, error) { return e.Accounts(), nil }))
	type login struct {
		siteBody
		OpenBrowser *bool `json:"open_browser"`
	}
	m.HandleFunc("POST /v1/account/login", tell(looseBody, func(_ *http.Request, in login) (any, error) {
		url, _, err := e.StartLogin(s.Context, in.Site, in.OpenBrowser == nil || *in.OpenBrowser)
		return withStatus{202, map[string]string{"authorize_url": url}}, err
	}, or(409, "login_failed")))
	unknown := on(engine.ErrUnknownServer, 404, "unknown_server")
	m.HandleFunc("POST /v1/account/logout", tell(looseBody, func(r *http.Request, in siteBody) (any, error) {
		err := e.Logout(r.Context(), in.Site)
		return e.Status(), err
	}, unknown, or(500, "logout_failed")))
	type home struct {
		Site *string `json:"site"` // "" is no server
	}
	m.HandleFunc("PUT /v1/account/home", tell(looseBody, func(r *http.Request, in home) (any, error) {
		if in.Site == nil {
			return nil, badRequest(nil)
		}
		err := e.SetHome(r.Context(), *in.Site)
		return e.Status(), err
	}, unknown, or(500, "home_failed")))
	type choice struct {
		Account string `json:"account"`
	}
	m.HandleFunc("POST /v1/account/switch", tell(looseBody, func(r *http.Request, in choice) (any, error) {
		if in.Account == "" {
			return nil, badRequest(nil)
		}
		err := e.SwitchAccount(r.Context(), in.Account)
		st := e.Status()
		if err != nil && st.Account != nil && st.Account.ID == in.Account && !errors.Is(err, engine.ErrUnknownAccount) && !errors.Is(err, engine.ErrSignInRequired) {
			e.Kick() // the switch holds; the daemon loop retries the sync
			err = nil
		}
		return st, err
	}, on(engine.ErrUnknownAccount, 404, "unknown_account"), on(engine.ErrSignInRequired, 409, "sign_in_required"), or(502, "switch_failed")))
	m.HandleFunc("GET /v1/integrations/agents", limited(15*time.Second, ask(func(r *http.Request) (any, error) {
		out, err := e.Agents(r.Context())
		if remote.HTTPStatus(err) == http.StatusNotFound {
			err = errors.New("the server is older than this mm")
		}
		return out, err
	}, or(502, "agents_unavailable"))))
	m.HandleFunc("DELETE /v1/integrations/agents/{id}", limited(30*time.Second, ask(func(r *http.Request) (any, error) {
		err := e.AgentDisconnect(r.Context(), r.URL.Query().Get("server"), r.PathValue("id"))
		if remote.HTTPStatus(err) == http.StatusNotFound {
			err = refused{404, "agent_not_disconnected", err}
		}
		return nil, err
	}, or(502, "agent_not_disconnected"))))
}

func (s *Server) companyRoutes(m *http.ServeMux) {
	e := s.E
	m.HandleFunc("POST /v1/sync", ask(func(r *http.Request) (any, error) {
		err := e.SyncNow(r.Context())
		return e.Companies(), err
	}, or(502, "sync_failed")))
	m.HandleFunc("GET /v1/companies", ask(func(*http.Request) (any, error) { return e.Companies(), nil }))
	m.HandleFunc("POST /v1/companies/{slug}/rotate", ask(func(r *http.Request) (any, error) {
		return map[string]bool{"rotated": true}, e.Rotate(r.Context(), r.PathValue("slug"))
	}, or(502, "rotate_failed")))
	m.HandleFunc("GET /v1/companies/{slug}/projects", ask(func(r *http.Request) (any, error) {
		return e.Projects(r.Context(), r.PathValue("slug"))
	}, or(502, "catalog_failed")))
	changed := on(engine.ErrAccountChanged, 409, "account_changed")
	m.HandleFunc("PUT /v1/companies/{slug}/prefs", companyWrite(tell(looseBody, func(r *http.Request, in engine.PrefsChange) (any, error) {
		return e.SetPrefs(r.Context(), account(r), r.PathValue("slug"), in)
	}, changed, or(400, "prefs_failed"))))
	type folder struct {
		Folder string `json:"folder"`
	}
	const folderPath = " /v1/companies/{slug}/projects/{project}/folder"
	m.HandleFunc("PUT"+folderPath, companyWrite(tell(looseBody, func(r *http.Request, in folder) (any, error) {
		if in.Folder == "" {
			return nil, badRequest(nil)
		}
		mapped, err := e.MapProject(account(r), r.PathValue("slug"), r.PathValue("project"), in.Folder)
		return folder{mapped}, err
	}, changed, or(400, "map_failed"))))
	m.HandleFunc("DELETE"+folderPath, companyWrite(ask(func(r *http.Request) (any, error) {
		_, err := e.MapProject(account(r), r.PathValue("slug"), r.PathValue("project"), "")
		return nil, err
	}, changed, or(400, "map_failed"))))
}

// hiveRoutes: mm hive projects, and that the person connected an account in a
// terminal. The rest of mm hive is in personRoutes.
func (s *Server) hiveRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /v1/accounts/changed", ask(func(*http.Request) (any, error) {
		s.E.HiveChanged()
		return nil, nil
	}))
	const path = " /v1/companies/{slug}/hive/projects"
	failed := or(502, "catalog_failed")
	m.HandleFunc("GET"+path, ask(func(r *http.Request) (any, error) {
		return s.E.HiveProjects(r.Context(), r.PathValue("slug"))
	}, failed))
	type choice struct {
		On *bool `json:"on"`
	}
	m.HandleFunc("PUT"+path, companyWrite(tell(looseBody, func(r *http.Request, in choice) (any, error) {
		if in.On == nil {
			return nil, badRequest(nil)
		}
		return s.E.KeepHiveProjects(r.Context(), account(r), r.PathValue("slug"), *in.On)
	}, on(engine.ErrAccountChanged, 409, "account_changed"), failed)))
}

// skillRoutes also mounts MCP, which serves the same skills.
func (s *Server) skillRoutes(m *http.ServeMux) {
	e := s.E
	enrolled := func() []string {
		var slugs []string
		for _, company := range e.Companies() {
			if company.Enrolled {
				slugs = append(slugs, company.Slug)
			}
		}
		return slugs
	}
	mcpServer := &mcp.Server{
		Local:     mcp.Endpoint{URL: s.endpoint.URL, Token: s.endpoint.Token},
		Companies: enrolled,
		Channels:  e.MCPChannels,
		Hub:       e.MCPHub,
		Skills:    e.Skills,
		Audit:     e.Audit,
		AliasFile: AliasFile(s.Layout),
	}
	m.Handle("/mcp", mcpServer)
	m.HandleFunc("GET /v1/mcp/aliases", ask(func(*http.Request) (any, error) { return mcpServer.AliasReport(), nil }))
	m.HandleFunc("GET /v1/skills", ask(func(r *http.Request) (any, error) {
		out, err := e.Skills(r.Context(), "skills/list", "", enrolled())
		if err == nil && out.Error != nil {
			err = errors.New("")
		}
		return out.Result, err
	}, or(502, "skills_unavailable")))
	type skill struct {
		Files map[string][]byte `json:"files"`
	}
	skillBody := func(w http.ResponseWriter, r *http.Request, v any) error {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(v); err != nil {
			return badRequest(err)
		}
		return nil
	}
	m.HandleFunc("PUT /v1/skills/{company}/{skill}", tell(skillBody, func(r *http.Request, in skill) (any, error) {
		if in.Files == nil {
			return nil, badRequest(nil)
		}
		return nil, e.SkillWrite(r.Context(), r.PathValue("company"), r.PathValue("skill"), in.Files)
	}, or(502, "skill_not_published")))
	m.HandleFunc("DELETE /v1/skills/{company}/{skill}", ask(func(r *http.Request) (any, error) {
		return nil, e.SkillWrite(r.Context(), r.PathValue("company"), r.PathValue("skill"), nil)
	}, or(502, "skill_not_removed")))
}

func (s *Server) daemonRoutes(m *http.ServeMux) {
	result := tell(looseBody, func(r *http.Request, in remote.Result) (any, error) {
		return nil, s.E.AppResult(r.PathValue("id"), in)
	}, or(404, "not_found"))
	m.HandleFunc("POST /v1/inbox-open/{id}/result", result)
	m.HandleFunc("POST /v1/device-commands/{id}/result", result)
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
	m.HandleFunc("POST /v1/update", ask(func(r *http.Request) (any, error) {
		if s.Update == nil {
			return nil, refused{409, "not_a_daemon", nil}
		}
		return s.Update(r.Context())
	}, or(502, "update_failed")))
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
