// Package fake is an in-memory server for mm's unit tests. It follows the
// wire shapes of server/ closely enough to exercise the
// protocol, and records what clients did. Production code never imports it.
package fake

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"time"

	"megamind/node/internal/mcp"
)

var raw64 = base64.RawURLEncoding

// Command is a queued device command.
type Command struct {
	ID      string
	Kind    string
	Args    map[string]any
	Expires time.Time
	Status  string
	Result  map[string]any
	Owner   map[string]any // owner_input: the server's attestation
	Task    string         // task_id: the task its prompt gives
}

// Device is a registered computer.
type Device struct {
	ID, Slug, Account, Hash string
	Label                   string
	Revoked                 bool
	Prefs                   map[string]any
	Hellos                  []map[string]any
	Byes                    []map[string]any
	Calls                   map[string][]map[string]any
}

// Server is the fake site and hubs on one TLS origin.
type Server struct {
	*httptest.Server
	mu sync.Mutex

	key     ed25519.PrivateKey
	Members map[string][]string // account -> slugs
	Names   map[string]string   // slug -> name
	// Prefix maps slug to its api_prefix (default /api/<slug>).
	Prefix map[string]string
	// codes waiting for /token
	codes map[string]codeGrant
	// refresh token -> account; spent tokens are remembered for reuse detection
	refresh map[string]string
	spent   map[string]bool
	// spentBy remembers whose spent token it was (RevokeFamilyOnReuse).
	spentBy  map[string]string
	access   map[string]accessGrant
	Reused   int
	Devices  map[string]*Device // by hash
	Commands map[string][]*Command
	Revokes  []string // slugs whose self-revoke was called
	// SelfRevokeMissing makes devices/self/revoke answer like a hub
	// older than the route.
	SelfRevokeMissing    bool
	RejectV7Hello        bool
	RequireStatusSession bool
	// ReadOnlyRole lists only the read tools, as a hub does for a readonly
	// member; Spaces lists the Space tools.
	ReadOnlyRole bool
	Spaces       bool
	// HelloFeatures is the features list hello answers (space_sessions_v1…).
	HelloFeatures []string
	// SpaceRefusal, when set, makes hello with space_id fail with this code
	// and detail.reason SpaceRefusalReason.
	SpaceRefusal       string
	ReplyRefusal       string // code every reply_request answers
	SpaceRefusalReason string
	// ProxyHandler handles authenticated fixture traffic on the proxy surface.
	ProxyHandler http.Handler
	// PrefsDisabled lists slugs whose hub has device prefs turned off.
	PrefsDisabled map[string]bool
	// DenyEvents makes every events stream answer 403.
	DenyEvents bool
	AccessTTL  int
	// TokenStatus, when non-zero, makes the token endpoint answer that
	// HTTP status (e.g. 502/503 from a proxy) without touching any grant.
	TokenStatus int
	// RevokeFamilyOnReuse makes a reused refresh token revoke every refresh
	// and access token of that account, like the real site.
	RevokeFamilyOnReuse bool
	// PersonalReports are the personal area snapshots by "account/device";
	// PersonalQueue is handed out (once) to the next command poll, and
	// PersonalResults keeps the answers by command id.
	PersonalReports map[string]map[string]any
	PersonalQueue   []map[string]any
	PersonalResults map[string]map[string]any
	// Agents are the personal agents of each account; nil answers 404 (a
	// server without the route). Skills answers /api/me/skills.
	Agents map[string][]map[string]any
	Skills func(account, method, uri string, companies []string) map[string]any
	// SkillWrite takes a PUT or DELETE of company/skill; a code refuses it.
	SkillWrite func(method, skill string, files map[string][]byte) (code, message string)
	// CompaniesStatus, when non-zero, makes /api/me/companies answer it.
	CompaniesStatus int
	// Down, when non-zero, is the status of every answer.
	Down int
	// Rows replaces the rows of /api/me/companies: a server that lies, or the
	// site of mm 0.5.0, whose companies had addresses of their own.
	Rows func(account string) []map[string]string
	// Seen are the credentials this server received: bearers and refresh tokens.
	Seen          map[string]bool
	Projects      map[string][]map[string]any
	Ops           map[string]any
	ProjectStatus map[string]any
	OwnStatus     map[string]any
	Who           map[string]any
	streams       map[string][]chan string // device hash -> SSE channels
	nextID        int

	// hubUnknown lists "account/slug" pairs the company refuses (403
	// not_a_member).
	hubUnknown map[string]bool
	// counts records calls per kind ("register", "companies").
	counts map[string]int
}

type codeGrant struct{ account, redirect, challenge, nonce string }
type accessGrant struct {
	account string
	expires time.Time
}

// New starts the fake. Account "acc_aaaaaaaaaaaaaaaaaaaa" exists.
func New() *Server {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	s := &Server{key: key, Members: map[string][]string{}, Names: map[string]string{}, Prefix: map[string]string{}, codes: map[string]codeGrant{},
		refresh: map[string]string{}, spent: map[string]bool{}, access: map[string]accessGrant{}, Devices: map[string]*Device{},
		Commands: map[string][]*Command{}, AccessTTL: 900, Projects: map[string][]map[string]any{}, streams: map[string][]chan string{}}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	return s
}

// Client is an HTTPS client trusting the fake that never follows redirects.
func (s *Server) Client() *http.Client {
	c := s.Server.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

func secret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return raw64.EncodeToString(b)
}

func (s *Server) id() string {
	s.nextID++
	return fmt.Sprintf("r%014d", s.nextID)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func failw(w http.ResponseWriter, status int, code string) {
	reply(w, status, map[string]string{"error": code, "message": code})
}

func (s *Server) prefix(slug string) string {
	if p := s.Prefix[slug]; p != "" {
		return p
	}
	return "/api/" + slug
}

func (s *Server) jwt(claims map[string]any) string {
	h := sha256.Sum256(s.key.Public().(ed25519.PublicKey))
	head, _ := json.Marshal(map[string]string{"alg": "EdDSA", "typ": "JWT", "kid": raw64.EncodeToString(h[:])})
	body, _ := json.Marshal(claims)
	msg := raw64.EncodeToString(head) + "." + raw64.EncodeToString(body)
	return msg + "." + raw64.EncodeToString(ed25519.Sign(s.key, []byte(msg)))
}

// Authorize plays the browser: it approves the authorization URL as account
// and delivers the code to the loopback redirect.
func (s *Server) Authorize(account, authorizeURL string) error {
	req, _ := http.NewRequest(http.MethodGet, authorizeURL, nil)
	req.Header.Set("X-Fake-Account", account)
	resp, err := s.Client().Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusSeeOther || loc == "" {
		return fmt.Errorf("authorize answered %d", resp.StatusCode)
	}
	cb, err := http.Get(loc)
	if err != nil {
		return err
	}
	cb.Body.Close()
	if cb.StatusCode != 200 {
		return fmt.Errorf("callback answered %d", cb.StatusCode)
	}
	return nil
}

// AuthorizePage is Authorize, but it returns the loopback page the browser
// would show (status and body) instead of requiring a 200.
func (s *Server) AuthorizePage(account, authorizeURL string) (int, string, error) {
	req, _ := http.NewRequest(http.MethodGet, authorizeURL, nil)
	req.Header.Set("X-Fake-Account", account)
	resp, err := s.Client().Do(req)
	if err != nil {
		return 0, "", err
	}
	resp.Body.Close()
	cb, err := http.Get(resp.Header.Get("Location"))
	if err != nil {
		return 0, "", err
	}
	defer cb.Body.Close()
	b, err := io.ReadAll(cb.Body)
	return cb.StatusCode, cb.Header.Get("Content-Type") + "\n" + string(b), err
}

func (s *Server) bearerAccount(r *http.Request) string {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	g, ok := s.access[tok]
	if !ok || time.Now().After(g.expires) {
		return ""
	}
	return g.account
}

// SetHubUnknown makes the hub of slug refuse account as not a member.
func (s *Server) SetHubUnknown(account, slug string, unknown bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hubUnknown == nil {
		s.hubUnknown = map[string]bool{}
	}
	s.hubUnknown[account+"/"+slug] = unknown
}

// Count returns how many calls of kind the fake served.
func (s *Server) Count(kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[kind]
}

func (s *Server) count(kind string) {
	if s.counts == nil {
		s.counts = map[string]int{}
	}
	s.counts[kind]++
}

// hubMember is membership as the hub sees it.
func (s *Server) hubMember(account, slug string) bool {
	return s.member(account, slug) && !s.hubUnknown[account+"/"+slug]
}

func (s *Server) member(account, slug string) bool {
	for _, m := range s.Members[account] {
		if m == slug {
			return true
		}
	}
	return false
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	locked := true
	defer func() {
		if locked {
			s.mu.Unlock()
		}
	}()
	issuer := s.URL
	p := r.URL.Path
	if s.Seen == nil {
		s.Seen = map[string]bool{}
	}
	s.Seen[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] = true
	switch {
	case s.Down != 0:
		failw(w, s.Down, "temporarily_unavailable")
	case p == "/.well-known/openid-configuration":
		reply(w, 200, map[string]string{"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token", "jwks_uri": issuer + "/.well-known/jwks.json"})
	case p == "/.well-known/jwks.json":
		pub := s.key.Public().(ed25519.PublicKey)
		h := sha256.Sum256(pub)
		reply(w, 200, map[string]any{"keys": []map[string]string{{"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "kid": raw64.EncodeToString(h[:]), "x": raw64.EncodeToString(pub)}}})
	case p == "/authorize":
		q := r.URL.Query()
		account := r.Header.Get("X-Fake-Account")
		if q.Get("client_id") != "megamind-app" || q.Get("code_challenge_method") != "S256" || q.Get("state") == "" || q.Get("nonce") == "" || account == "" ||
			!strings.HasPrefix(q.Get("redirect_uri"), "http://127.0.0.1:") {
			failw(w, 400, "invalid_request")
			return
		}
		code := secret()
		s.codes[code] = codeGrant{account, q.Get("redirect_uri"), q.Get("code_challenge"), q.Get("nonce")}
		http.Redirect(w, r, q.Get("redirect_uri")+"?code="+code+"&state="+q.Get("state"), http.StatusSeeOther)
	case p == "/token":
		if s.TokenStatus != 0 {
			failw(w, s.TokenStatus, "temporarily_unavailable")
			return
		}
		_ = r.ParseForm()
		f := r.PostForm
		var account, nonce string
		switch f.Get("grant_type") {
		case "authorization_code":
			g, ok := s.codes[f.Get("code")]
			sum := sha256.Sum256([]byte(f.Get("code_verifier")))
			if !ok || g.redirect != f.Get("redirect_uri") || raw64.EncodeToString(sum[:]) != g.challenge {
				failw(w, 400, "invalid_grant")
				return
			}
			delete(s.codes, f.Get("code"))
			account, nonce = g.account, g.nonce
		case "refresh_token":
			rt := f.Get("refresh_token")
			s.Seen[rt] = true
			if s.spent[rt] {
				s.Reused++
				if who := s.spentBy[rt]; s.RevokeFamilyOnReuse && who != "" {
					for k, a := range s.refresh {
						if a == who {
							delete(s.refresh, k)
						}
					}
					for k, g := range s.access {
						if g.account == who {
							delete(s.access, k)
						}
					}
				}
				failw(w, 400, "invalid_grant")
				return
			}
			a, ok := s.refresh[rt]
			if !ok {
				failw(w, 400, "invalid_grant")
				return
			}
			delete(s.refresh, rt)
			s.spent[rt] = true
			if s.spentBy == nil {
				s.spentBy = map[string]string{}
			}
			s.spentBy[rt] = a
			account = a
		default:
			failw(w, 400, "unsupported_grant_type")
			return
		}
		access, refresh := secret(), secret()
		s.access[access] = accessGrant{account, time.Now().Add(time.Duration(s.AccessTTL) * time.Second)}
		s.refresh[refresh] = account
		out := map[string]any{"access_token": access, "refresh_token": refresh, "expires_in": s.AccessTTL, "token_type": "Bearer"}
		if nonce != "" {
			now := time.Now().Unix()
			out["id_token"] = s.jwt(map[string]any{"iss": issuer, "sub": account, "aud": "megamind-app", "azp": "megamind-app", "iat": now, "exp": now + 900, "nonce": nonce})
		}
		reply(w, 200, out)
	case p == "/api/me/skills" && s.Skills != nil:
		var in struct {
			Method, URI string
			Companies   []string
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		reply(w, 200, s.Skills(s.bearerAccount(r), in.Method, in.URI, in.Companies))
	case strings.HasPrefix(p, "/api/me/skills/") && s.SkillWrite != nil:
		if s.bearerAccount(r) == "" {
			failw(w, 401, "invalid_token")
			return
		}
		var in struct{ Files map[string][]byte }
		_ = json.NewDecoder(r.Body).Decode(&in)
		code, message := s.SkillWrite(r.Method, strings.TrimPrefix(p, "/api/me/skills/"), in.Files)
		if code != "" {
			reply(w, 409, map[string]string{"error": code, "message": message})
			return
		}
		w.WriteHeader(204)
	case strings.HasPrefix(p, "/api/me/agents") && s.Agents != nil:
		a, id := s.bearerAccount(r), strings.TrimPrefix(strings.TrimPrefix(p, "/api/me/agents"), "/")
		i := slices.IndexFunc(s.Agents[a], func(v map[string]any) bool { return v["id"] == id })
		switch {
		case a == "":
			failw(w, 401, "unauthenticated")
		case r.Method == http.MethodGet:
			reply(w, 200, map[string]any{"address": s.URL + "/mcp", "agents": append([]map[string]any{}, s.Agents[a]...)})
		case i < 0:
			failw(w, 404, "not_found")
		default:
			s.Agents[a] = slices.Delete(s.Agents[a], i, i+1)
			w.WriteHeader(204)
		}
	case strings.HasPrefix(p, "/api/me/personal/"):
		a := s.bearerAccount(r)
		if a == "" {
			failw(w, 401, "unauthenticated")
			return
		}
		rest := strings.TrimPrefix(p, "/api/me/personal/")
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(rest, "devices/"):
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			if s.PersonalReports == nil {
				s.PersonalReports = map[string]map[string]any{}
			}
			s.PersonalReports[a+"/"+strings.TrimPrefix(rest, "devices/")] = in
			reply(w, 200, map[string]any{"ok": true})
		case r.Method == http.MethodDelete && strings.HasPrefix(rest, "devices/"):
			delete(s.PersonalReports, a+"/"+strings.TrimPrefix(rest, "devices/"))
			w.WriteHeader(204)
		case r.Method == http.MethodGet && strings.HasSuffix(rest, "/commands"):
			cmds := s.PersonalQueue
			s.PersonalQueue = nil
			if cmds == nil {
				cmds = []map[string]any{}
			}
			reply(w, 200, map[string]any{"commands": cmds})
		case r.Method == http.MethodPost && strings.HasSuffix(rest, "/result"):
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			if s.PersonalResults == nil {
				s.PersonalResults = map[string]map[string]any{}
			}
			s.PersonalResults[strings.TrimSuffix(strings.TrimPrefix(rest, "commands/"), "/result")] = in
			w.WriteHeader(204)
		default:
			failw(w, 404, "not_found")
		}
	case p == "/api/me":
		a := s.bearerAccount(r)
		if a == "" {
			failw(w, 401, "unauthenticated")
			return
		}
		reply(w, 200, map[string]string{"id": a, "email": a + "@example.test", "name": "Person " + a[4:8]})
	case p == "/api/me/companies":
		s.count("companies")
		if s.CompaniesStatus != 0 {
			failw(w, s.CompaniesStatus, "temporarily_unavailable")
			return
		}
		a := s.bearerAccount(r)
		if a == "" {
			failw(w, 401, "unauthenticated")
			return
		}
		rows := []map[string]string{}
		for _, slug := range s.Members[a] {
			api := issuer + s.prefix(slug)
			name := s.Names[slug]
			if name == "" {
				name = strings.ToUpper(slug)
			}
			row := map[string]string{"slug": slug, "name": name, "mcp_url": api + "/mcp", "events_url": api + "/events", "api_prefix": s.prefix(slug), "role": "creator", "state": "active"}
			rows = append(rows, row)
		}
		if s.Rows != nil {
			rows = s.Rows(a)
		}
		reply(w, 200, rows)
	case strings.HasPrefix(p, "/api/me/companies/") && strings.HasSuffix(p, "/devices"):
		a := s.bearerAccount(r)
		slug := strings.TrimSuffix(strings.TrimPrefix(p, "/api/me/companies/"), "/devices")
		var in struct {
			Hash  string `json:"credential_hash"`
			Label string `json:"label"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if a == "" {
			failw(w, 401, "unauthenticated")
			return
		}
		s.count("register")
		if !s.hubMember(a, slug) {
			failw(w, 403, "not_a_member")
			return
		}
		d := s.Devices[in.Hash]
		if d == nil {
			d = &Device{ID: s.id(), Slug: slug, Account: a, Hash: in.Hash, Label: in.Label}
			s.Devices[in.Hash] = d
		}
		reply(w, 200, map[string]string{"device_id": d.ID, "user": "u" + a[4:12], "role": "creator"})
	default:
		for slug := range s.Names {
			if rest, ok := strings.CutPrefix(p, s.prefix(slug)+"/"); ok {
				if h := s.ProxyHandler; h != nil && (rest == "mcp" || rest == "events" || rest == "send" || rest == "chat" || rest == "devices/ssh-key" || rest == "devices/ssh-profile" || rest == "devices/ssh-ca" || rest == "devices/ssh-cert" || rest == "ops" || rest == "me/requests" || strings.HasPrefix(rest, "me/requests/") || rest == "me/mentions" || rest == "me/operator-grants" || strings.HasPrefix(rest, "me/operator-grants/") || rest == "me/operator-audit" || rest == "board" || strings.HasPrefix(rest, "board/") || rest == "telemetry" || rest == "chat/channels" || strings.HasPrefix(rest, "person/") || strings.Contains(rest, "/attachments/")) {
					if _, status := s.device(r, slug); status != 0 {
						failw(w, status, "unauthenticated")
						return
					}
					locked = false
					s.mu.Unlock()
					h.ServeHTTP(w, r)
					return
				}
				if rest == "events" {
					locked = false
					s.mu.Unlock()
					s.events(w, r, slug)
					return
				}
				s.hub(w, r, slug, rest)
				return
			}
		}
		failw(w, 404, "not_found")
	}
}

func bearerHash(r *http.Request) string {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

// device authenticates a hub request; s.mu is held.
func (s *Server) device(r *http.Request, slug string) (*Device, int) {
	d := s.Devices[bearerHash(r)]
	if d == nil || d.Slug != slug {
		return nil, 401
	}
	if d.Revoked {
		return nil, 401
	}
	if !s.hubMember(d.Account, slug) {
		return nil, 403
	}
	return d, 0
}

func (s *Server) hub(w http.ResponseWriter, r *http.Request, slug, rest string) {
	if rest == "devices/self/revoke" {
		if s.SelfRevokeMissing {
			// A hub older than the route sends this to /devices/{id}/revoke,
			// which wants a browser login and answers 401 to a device bearer.
			failw(w, 401, "unauthenticated")
			return
		}
		d := s.Devices[bearerHash(r)]
		if d == nil || d.Slug != slug {
			failw(w, 401, "unauthenticated")
			return
		}
		d.Revoked = true
		s.Revokes = append(s.Revokes, slug)
		reply(w, 200, map[string]bool{"revoked": true})
		return
	}
	d, status := s.device(r, slug)
	if d == nil {
		failw(w, status, map[int]string{401: "unauthenticated", 403: "forbidden"}[status])
		return
	}
	switch {
	case rest == "devices/rotate":
		tok := secret()
		sum := sha256.Sum256([]byte(tok))
		delete(s.Devices, d.Hash)
		d.Hash = hex.EncodeToString(sum[:])
		s.Devices[d.Hash] = d
		reply(w, 200, map[string]string{"credential": tok, "device_id": d.ID})
	case rest == "me/device-prefs" && s.PrefsDisabled[slug]:
		reply(w, 501, map[string]string{"error": "feature_disabled", "feature": "device_prefs", "flag": "MEGAMIND_DEVICE_PREFS"})
	case rest == "me/device-prefs":
		if r.Method == http.MethodPut {
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			d.Prefs = in
		}
		reply(w, 200, d.Prefs)
	case rest == "ops" && s.Ops != nil:
		reply(w, 200, s.Ops)
	case rest == "mcp":
		var rpc struct {
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
				Meta      map[string]any `json:"_meta"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		if rpc.Method == "tools/list" {
			tools := []map[string]any{}
			for _, t := range mcp.CompanyTools() {
				read, _ := t["annotations"].(map[string]any)["readOnlyHint"].(bool)
				space := slices.Contains([]string{"list_spaces", "read_space", "set_space_work"}, t["name"].(string))
				if (s.ReadOnlyRole && !read) || (space && !s.Spaces) {
					continue
				}
				tools = append(tools, t)
			}
			reply(w, 200, map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"tools": tools}})
			return
		}
		if rpc.Params.Arguments == nil {
			rpc.Params.Arguments = map[string]any{}
		}
		caller, _ := rpc.Params.Meta[mcp.SessionMeta].(string)
		if caller == "" {
			caller, _ = rpc.Params.Arguments["session_id"].(string)
		}
		var payload any = map[string]any{}
		isError := false
		if d.Calls == nil {
			d.Calls = make(map[string][]map[string]any)
		}
		if rpc.Params.Meta != nil {
			rpc.Params.Arguments["_meta"] = rpc.Params.Meta
		}
		d.Calls[rpc.Params.Name] = append(d.Calls[rpc.Params.Name], rpc.Params.Arguments)
		switch rpc.Params.Name {
		case "hello":
			if s.RejectV7Hello && rpc.Params.Arguments["agent_protocol"] == "v7" {
				isError = true
				payload = map[string]any{"error": map[string]string{"code": "invalid_request", "message": "fixture hello rejected"}}
				break
			}
			if _, ok := rpc.Params.Arguments["space_id"]; ok && s.SpaceRefusal != "" {
				isError = true
				payload = map[string]any{"error": map[string]any{"code": s.SpaceRefusal, "message": "fixture space refused", "detail": map[string]string{"reason": s.SpaceRefusalReason}}}
				break
			}
			d.Hellos = append(d.Hellos, rpc.Params.Arguments)
			session := map[string]any{"owner_id": "u", "device_id": d.ID}
			if space, ok := rpc.Params.Arguments["space_id"].(string); ok {
				session["space_id"] = space
			}
			features := s.HelloFeatures
			if features == nil {
				features = []string{}
			}
			payload = map[string]any{"session": session, "features": features}
		case "bye":
			d.Byes = append(d.Byes, rpc.Params.Arguments)
		case "get_status":
			if s.RequireStatusSession && caller != personalSessionID(d.ID) && rpc.Params.Meta["megamind/personal"] == nil && !slices.ContainsFunc(d.Hellos, func(args map[string]any) bool { return args["session_id"] == caller }) {
				isError = true
				payload = map[string]any{"error": map[string]string{"code": "not_found", "message": "No caller session with this id"}}
				break
			}
			if rpc.Params.Arguments["scope"] == "project" {
				payload = s.ProjectStatus
			} else {
				payload = s.OwnStatus
			}
		case "list_sessions":
			payload = s.Who
		case "read_inbox":
			// A cursor marks its page delivered; the fixture then has nothing new.
			if c, _ := rpc.Params.Arguments["cursor"].(string); c != "" {
				payload = map[string]any{"items": []map[string]string{}, "cursor": c}
			} else {
				payload = map[string]any{"items": []map[string]string{{"id": "fixture-item"}}, "cursor": "fixture-cursor"}
			}
		case "reply_request":
			if s.ReplyRefusal != "" {
				isError = true
				payload = map[string]any{"error": map[string]string{"code": s.ReplyRefusal, "message": "fixture refusal"}}
			}
		case "list_projects":
			payload = map[string]any{"items": s.Projects[slug]}
		case "delegate_task":
			payload = map[string]any{"id": "fixturetask0001", "state": "sent"}
		case "wait_for":
			payload = map[string]any{"ready": []any{}, "pending": rpc.Params.Arguments["ids"]}
			if ids, _ := rpc.Params.Arguments["ids"].([]any); len(ids) == 1 && ids[0] == "fixturetask0001" {
				payload = map[string]any{"ready": []any{map[string]any{"id": ids[0], "state": "done", "result": "fixture answer"}}, "pending": []any{}}
			}
		}
		text, _ := json.Marshal(payload)
		result := map[string]any{"content": []map[string]string{{"type": "text", "text": string(text)}}}
		if isError {
			result["isError"] = true
		}
		reply(w, 200, map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
	case rest == "device/commands":
		items := []map[string]any{}
		for _, c := range s.Commands[d.Hash] {
			if c.Status == "queued" {
				c.Status = "running"
				item := map[string]any{"id": c.ID, "kind": c.Kind, "args": c.Args, "status": "running", "expires_at": c.Expires.UTC().Format("2006-01-02 15:04:05.000Z")}
				if c.Owner != nil {
					item["owner_input"] = c.Owner
				}
				if c.Task != "" {
					item["task_id"] = c.Task
				}
				items = append(items, item)
			}
		}
		reply(w, 200, map[string]any{"items": items})
	case strings.HasPrefix(rest, "device/commands/") && strings.HasSuffix(rest, "/result"):
		id := strings.TrimSuffix(strings.TrimPrefix(rest, "device/commands/"), "/result")
		for _, c := range s.Commands[d.Hash] {
			if c.ID == id && c.Status == "running" {
				var in map[string]any
				_ = json.NewDecoder(r.Body).Decode(&in)
				c.Result, c.Status = in, "done"
				w.WriteHeader(204)
				return
			}
		}
		failw(w, 404, "not_found")
	default:
		failw(w, 404, "not_found")
	}
}

func (s *Server) events(w http.ResponseWriter, r *http.Request, slug string) {
	s.mu.Lock()
	d, status := s.device(r, slug)
	deny := s.DenyEvents
	var ch chan string
	if d != nil && !deny {
		ch = make(chan string, 8)
		s.streams[d.Hash] = append(s.streams[d.Hash], ch)
	}
	s.mu.Unlock()
	if deny {
		failw(w, 403, "forbidden")
		return
	}
	if d == nil {
		failw(w, status, "unauthenticated")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	fmt.Fprint(w, ": connected\n\n")
	w.(http.Flusher).Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case kind, ok := <-ch:
			if !ok {
				return
			}
			kind, data, whole := strings.Cut(kind, " ")
			if !whole {
				data = fmt.Sprintf(`{"kind":%q,"id":"x"}`, kind)
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
			w.(http.Flusher).Flush()
		}
	}
}

// Queue adds an inbox_open command for the device of account in slug and
// notifies its streams.
func (s *Server) Queue(account, slug string, args map[string]any) (*Command, error) {
	return s.QueueKind(account, slug, "inbox_open", args)
}

// QueueKind adds a device command of kind (inbox_open, open, close…).
func (s *Server) QueueKind(account, slug, kind string, args map[string]any) (*Command, error) {
	return s.QueueOwned(account, slug, kind, args, nil)
}

// QueueOwned is QueueKind with the server's word that the owner made it.
func (s *Server) QueueOwned(account, slug, kind string, args, owner map[string]any) (*Command, error) {
	return s.queue(account, slug, Command{Kind: kind, Args: args, Owner: owner})
}

// QueueTask is an open whose prompt is a task the server follows.
func (s *Server) QueueTask(account, slug string, args map[string]any, task string) (*Command, error) {
	return s.queue(account, slug, Command{Kind: "open", Args: args, Task: task})
}

func (s *Server) queue(account, slug string, c Command) (*Command, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	event := "command"
	if c.Kind == "inbox_open" {
		event = "control" // the hub's kind for inbox_open
	}
	for hash, d := range s.Devices {
		if d.Account == account && d.Slug == slug && !d.Revoked {
			c.ID, c.Expires, c.Status = s.id(), time.Now().Add(5*time.Minute), "queued"
			s.Commands[hash] = append(s.Commands[hash], &c)
			for _, ch := range s.streams[hash] {
				select {
				case ch <- event:
				default:
				}
			}
			return &c, nil
		}
	}
	return nil, fmt.Errorf("no device for %s in %s", account, slug)
}

// Hint sends an event with its data to the streams of account in slug.
func (s *Server) Hint(account, slug, kind, data string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for hash, d := range s.Devices {
		if d.Account == account && d.Slug == slug {
			for _, ch := range s.streams[hash] {
				ch <- kind + " " + data
			}
		}
	}
}

// CloseStreams ends every open SSE stream (like a removal).
func (s *Server) CloseStreams() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for hash, chs := range s.streams {
		for _, ch := range chs {
			close(ch)
		}
		delete(s.streams, hash)
	}
}

// Row is a company as this server lists it.
func (s *Server) Row(slug string) map[string]string {
	api := s.URL + s.prefix(slug)
	return map[string]string{"slug": slug, "name": strings.ToUpper(slug), "mcp_url": api + "/mcp", "events_url": api + "/events", "api_prefix": s.prefix(slug), "role": "creator", "state": "active"}
}

// Issue gives account a refresh token, as a sign-in would.
func (s *Server) Issue(account string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	token := secret()
	s.refresh[token] = account
	return token
}

// Copy starts s as a copy of the accounts and sign-ins of from.
func (s *Server) Copy(from *Server) {
	from.mu.Lock()
	defer from.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for token, account := range from.refresh {
		s.refresh[token] = account
	}
}

// Enroll registers a computer of account by its bearer.
func (s *Server) Enroll(account, slug, bearer string) *Device {
	s.mu.Lock()
	defer s.mu.Unlock()
	sum := sha256.Sum256([]byte(bearer))
	d := &Device{ID: s.id(), Slug: slug, Account: account, Hash: hex.EncodeToString(sum[:])}
	s.Devices[d.Hash] = d
	return d
}

// Lock runs f with the fake's state locked.
func (s *Server) Lock(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// ExpireAllAccess makes every issued access token expired on the site (the
// client still believes them valid), as after a Mac sleep. Call under Lock.
func (s *Server) ExpireAllAccess() {
	for k, g := range s.access {
		g.expires = time.Now().Add(-time.Minute)
		s.access[k] = g
	}
}

// personalSessionID mirrors remote.PersonalSessionID (the hub derives the
// same id); fake cannot import remote, whose tests import fake.
func personalSessionID(device string) string {
	sum := sha256.Sum256([]byte("megamind-mcp-personal:" + device))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
}
