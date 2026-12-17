package main

import (
	"context"
	"crypto/cipher"
	"database/sql"
	"encoding/json"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	prm        = "/.well-known/oauth-protected-resource"
	as         = "/.well-known/oauth-authorization-server"
	oidc       = "/.well-known/openid-configuration"
	callback   = "/oauth/hub-callback"
	scope      = "megamind"
	maxRequest = 256 << 10
)

type broker struct {
	config
	remoteLimit      remoteLimiter
	ops              companyOps
	waCatalog        waCatalog
	hubCalls         chan struct{}
	grantCalls       grantHubBudget
	identityCalls    chan struct{}
	oauthCalls       [2]chan struct{}
	refreshCalls     [2]chan struct{}
	auditPurgeErrors atomic.Uint64
	db               *sql.DB
	cipher           cipher.AEAD
	http             *http.Client
	flowMu           sync.Mutex
	flows            map[string]*flow
	states           map[string]hubState
	dcrMu            sync.Mutex
	oauthLimits      [2]oauthWindow
	hubDCR           [2][32]chan struct{}
	refresh          [2][128]chan struct{}
	cacheMu          sync.Mutex
	catalogs         map[catalogKey]catalogEntry
	accountMu        sync.Mutex     // serializes account link refreshes in this process
	rotations        sync.WaitGroup // site token rotations in flight (shutdown waits for them)
	rotationMu       sync.Mutex
	stopping         bool // set on shutdown: no new site token rotation starts
	eventsHTTP       *http.Client
	streams          streamCounter // open events/stream per grant
	webhookHTTP      *http.Client
	webhooks         webhookWorkers
}

func main() {
	c, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	b, err := newBroker(c)
	if err != nil {
		log.Fatal(err)
	}
	defer b.db.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	b.clean(ctx)
	b.startCompanyOps(ctx)
	b.startWebhooks(ctx)
	s := &http.Server{Addr: c.listen, Handler: b.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		b.stopRotations()
		shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = s.Shutdown(shutdown)
	}()
	log.Printf("Megamind broker ouvindo em %s", c.listen)
	if err := s.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
	<-stopped
	// A rotation in flight holds the only usable site refresh token until it
	// is saved: let it finish (bounded by its own deadline) before exiting.
	finished := make(chan struct{})
	go func() { b.rotations.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(accountRotationTime + 2*time.Second):
		log.Printf("shutdown: a site token rotation did not finish")
	}
}

type connector struct {
	url, origin, path string
	personal          bool
}

func (c connector) audienceIndex() int {
	if c.personal {
		return 1
	}
	return 0
}

func (c connector) resource() string    { return c.url + "/mcp" }
func (c connector) metadataURL() string { return c.origin + prm + c.path + "/mcp" }
func (c connector) cookieName() string {
	if c.personal {
		return "__Host-megamind-personal"
	}
	return browserCookie
}
func (b *broker) megamind() connector {
	return connector{url: b.publicURL, origin: b.publicOrigin, path: b.publicPath}
}

type connectorKey struct{}

func (b *broker) connector(ctx context.Context) connector {
	if c, ok := ctx.Value(connectorKey{}).(connector); ok {
		return c
	}
	return b.megamind()
}

func (b *broker) handler() http.Handler {
	m := http.NewServeMux()
	route := func(pattern string, c connector, handler http.HandlerFunc) {
		m.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			tags := r.Header.Values("X-Megamind-Route")
			expected := "megamind"
			if c.personal {
				expected = "pessoal"
			}
			// Personal routes require the ingress marker. In particular /megamind/pessoal
			// must not match them after Caddy strips the Megamind prefix.
			if (len(tags) == 0 && c.personal) || (len(tags) != 0 && (len(tags) != 1 || tags[0] != expected)) {
				http.NotFound(w, r)
				return
			}
			handler(w, r.WithContext(context.WithValue(r.Context(), connectorKey{}, c)))
		})
	}
	main := b.megamind()
	for _, c := range []connector{main, b.personal} {
		if c.url == "" {
			continue
		}
		metadata := map[string]http.HandlerFunc{}
		if !c.personal {
			metadata[prm], metadata[prm+"/mcp"] = b.resourceMetadata, b.resourceMetadata
			metadata[as], metadata[oidc] = b.serverMetadata, b.serverMetadata
		}
		if c.path != "" {
			metadata[prm+c.path+"/mcp"] = b.resourceMetadata
			metadata[as+c.path], metadata[oidc+c.path], metadata[c.path+as] = b.serverMetadata, b.serverMetadata, b.serverMetadata
		}
		for path, handler := range metadata {
			route("GET "+path, c, handler)
		}
		prefix := "" // Existing reverse proxy strips the Megamind mount.
		if c.personal {
			prefix = c.path
		}
		route("POST "+prefix+"/oauth/register", c, b.register)
		route("GET "+prefix+"/oauth/authorize", c, b.authorize)
		route("GET "+prefix+callback, c, b.hubCallback)
		route("POST "+prefix+"/oauth/token", c, b.token)
		route(prefix+"/mcp", c, b.mcp)
	}
	m.HandleFunc("GET /healthz", b.health)
	m.HandleFunc("GET /service/{tenant}/vms", b.companyVMSnapshot)
	route("GET "+companiesRoute, main, b.companiesPage)
	if b.accountEnabled() {
		route("GET "+accountCallback, main, b.accountCallback)
	}
	route("POST "+companiesRoute, main, b.companiesAction)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Pragma", "no-cache")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		r.Body = http.MaxBytesReader(w, r.Body, maxRequest)
		m.ServeHTTP(w, r)
	})
}

func (b *broker) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	status := http.StatusOK
	if b.db.PingContext(ctx) != nil {
		status = http.StatusServiceUnavailable
	}
	sendJSON(w, status, map[string]any{"ok": status == http.StatusOK, "audit_purge_errors_total": b.auditPurgeErrors.Load()})
}

func (b *broker) resourceMetadata(w http.ResponseWriter, r *http.Request) {
	c := b.connector(r.Context())
	sendJSON(w, 200, map[string]any{"resource": c.resource(), "authorization_servers": []string{c.url}, "bearer_methods_supported": []string{"header"}, "scopes_supported": []string{scope}})
}
func (b *broker) serverMetadata(w http.ResponseWriter, r *http.Request) {
	c := b.connector(r.Context())
	sendJSON(w, 200, map[string]any{
		"issuer": c.url, "authorization_endpoint": c.url + "/oauth/authorize", "registration_endpoint": c.url + "/oauth/register", "token_endpoint": c.url + "/oauth/token",
		"scopes_supported": []string{scope}, "response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"}, "token_endpoint_auth_methods_supported": []string{"none"}, "code_challenge_methods_supported": []string{"S256"},
	})
}
func sendJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
func oauthError(w http.ResponseWriter, status int, code string) {
	sendJSON(w, status, map[string]string{"error": code})
}
func oauthErrorReason(w http.ResponseWriter, status int, code, reason string) {
	log.Printf("oauth %d %s (%s)", status, code, reason)
	oauthError(w, status, code)
}
func media(r *http.Request, want string) bool {
	actual, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && actual == want
}
func readForm(r *http.Request) (url.Values, bool) {
	if !media(r, "application/x-www-form-urlencoded") {
		return nil, false
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, false
	}
	return query(string(data))
}
func query(raw string) (url.Values, bool) {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return nil, false
	}
	for _, values := range q {
		if len(values) != 1 {
			return nil, false
		}
	}
	return q, true
}
func redirect(w http.ResponseWriter, r *http.Request, target string, q url.Values) {
	u, _ := url.Parse(target) // validated at configuration/start of the flow
	result := u.Query()
	for k, v := range q {
		result[k] = v
	}
	u.RawQuery = result.Encode()
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

var secretPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func (b *broker) clientIP(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if b.trustedProxy != nil && b.trustedProxy.Contains(net.ParseIP(host)) {
		// Caddy appends its immediate client to XFF. Ignore user-supplied left entries.
		all := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
		if i := strings.LastIndexByte(all, ','); i >= 0 {
			all = all[i+1:]
		}
		if ip := net.ParseIP(strings.TrimSpace(all)); ip != nil {
			return ip.String()
		}
	}
	return host
}
