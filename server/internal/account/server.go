package account

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/henrygd/beszel/internal/remote"
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

const timestamp = "2006-01-02T15:04:05.000Z"
const appClient = "megamind-app"

var raw64 = base64.RawURLEncoding

type mailer interface {
	Send(to, subject, body string) error
}

// Server is the whole program: accounts and memberships in server.db, and one
// megamind.Company for each company.
type Server struct {
	Config
	db, readDB                             *sql.DB
	seed                                   []byte             // server.key
	key                                    ed25519.PrivateKey // signs ID tokens
	loginBusy                              *sync.Map          // in-flight requests per browser challenge; no DB lock during mail delivery
	requestSlots, tokenSlots, webhookSlots chan struct{}
	downloadSlots                          chan struct{}
	tokenRate                              *tokenRate
	wake                                   chan struct{}
	bodyTimeout                            time.Duration // to receive a request
	// Personal agents: what is running for each, and their limits.
	running          running
	agentRate        minuteRate
	agentCalls       agentCalls
	webhooks         webhookWorkers
	auditPurgeErrors atomic.Uint64
	companiesMu      sync.Mutex
	open             map[string]*megamind.Company
}

// Open opens the data directory, creating it on the first start.
func Open(c Config) (*Server, error) {
	if err := os.MkdirAll(filepath.Join(c.Data, "companies"), 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(c.Data, 0o700); err != nil { // e-mails and messages: only this user
		return nil, err
	}
	seed, err := serverKey(filepath.Join(c.Data, "server.key"))
	if err != nil {
		return nil, err
	}
	path := filepath.Join(c.Data, "server.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // serialize writes (including owner checks) within the process
	if _, err = db.Exec(schema + remote.Schema); err != nil {
		db.Close()
		return nil, err
	}
	s := &Server{Config: c, db: db, seed: seed, loginBusy: new(sync.Map), open: map[string]*megamind.Company{}}
	s.key = idTokenKey(seed)
	s.readDB, err = sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(250)&_pragma=query_only(1)")
	if err != nil {
		db.Close()
		return nil, err
	}
	s.readDB.SetMaxOpenConns(4)
	s.readDB.SetMaxIdleConns(4)
	if err = s.readDB.Ping(); err != nil {
		s.Close()
		return nil, err
	}
	s.requestSlots = make(chan struct{}, 24)
	s.tokenSlots = make(chan struct{}, 4)
	s.webhookSlots = make(chan struct{}, 8)
	s.downloadSlots = make(chan struct{}, 32)
	s.tokenRate = &tokenRate{}
	if s.now == nil {
		s.now = time.Now
	}
	s.wake = make(chan struct{}, 1)
	s.bodyTimeout = 15 * time.Second
	if s.MCPURL == "" {
		s.MCPURL, s.PersonalMCPURL = s.URL+"/mcp", s.URL+"/pessoal/mcp"
	}
	if s.Machines == nil {
		s.Machines = &remote.Targets{}
	}
	s.Machines.Use(db, s.derive("megamind-ssh-audit-v1"))
	s.webhooks.client = publicClient(nil, nil)
	return s, nil
}

// Close closes every company and the accounts.
func (s *Server) Close() {
	s.companiesMu.Lock()
	defer s.companiesMu.Unlock()
	for slug, c := range s.open {
		if err := c.Close(); err != nil {
			log.Printf("company %s: close: %v", slug, err)
		}
		delete(s.open, slug)
	}
	s.readDB.Close()
	s.db.Close()
}

// serverKey reads the server's secret, making one on the first start.
func serverKey(path string) ([]byte, error) {
	seed := randBytes(32)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		_, err = f.WriteString(hex.EncodeToString(seed) + "\n")
		if e := f.Close(); err == nil {
			err = e
		}
		return seed, err
	}
	if !os.IsExist(err) {
		return nil, err
	}
	text, err := readSecretFile(path)
	if err != nil {
		return nil, err
	}
	if seed, err = hex.DecodeString(text); err != nil || len(seed) != 32 {
		return nil, fmt.Errorf("%s is damaged: expected 64 hexadecimal digits", path)
	}
	return seed, nil
}

// derive is a separate key for each purpose.
func (s *Server) derive(purpose string) []byte { return deriveFrom(s.seed, purpose) }

func deriveFrom(seed []byte, purpose string) []byte {
	key := sha256.Sum256(append([]byte(purpose+"\x00"), seed...))
	return key[:]
}

func idTokenKey(seed []byte) ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(deriveFrom(seed, "megamind-id-token-v1"))
}

// A bounded fixed-window limiter. Sources consume a map entry only if the
// global budget admits them. ipOf trusts only the private frontend or TCP peer.
type tokenRate struct {
	mu      sync.Mutex
	minute  int64
	total   int
	sources map[string]int
}

func (b *tokenRate) allow(minute int64, source string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sources == nil || b.minute != minute {
		b.minute, b.total, b.sources = minute, 0, make(map[string]int)
	}
	if b.total >= 600 || b.sources[source] >= 120 {
		return false
	}
	b.total++
	b.sources[source]++
	return true
}

func admit(slots chan struct{}) func() {
	select {
	case slots <- struct{}{}:
		return func() { <-slots }
	default:
		fail(503, "temporarily_unavailable", "Server busy; try again shortly")
	}
	return nil
}

func (s *Server) writeRequest(ctx context.Context, fn func(*sql.Tx)) {
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	defer func() {
		if p := recover(); p != nil {
			if err, ok := p.(error); ok && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (ctx.Err() != nil && errors.Is(err, sql.ErrTxDone))) {
				fail(503, "temporarily_unavailable", "Server busy; try again shortly")
			}
			panic(p)
		}
	}()
	tx, err := s.db.BeginTx(ctx, nil)
	must(err)
	defer tx.Rollback()
	fn(tx)
	must(tx.Commit())
}

type queryer interface {
	Exec(string, ...any) (sql.Result, error)
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

// A request either returns normally or aborts with an error. The transaction
// always rolls back on abort; only successful callbacks commit.
func (s *Server) write(fn func(*sql.Tx)) {
	tx, err := s.db.Begin()
	must(err)
	defer tx.Rollback()
	fn(tx)
	must(tx.Commit())
}

// Related authorization checks and reads share one WAL snapshot without
// acquiring the single writer connection.
func (s *Server) read(fn func(*sql.Tx)) {
	tx, err := s.readDB.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	must(err)
	defer tx.Rollback()
	fn(tx)
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
func exec(q queryer, text string, args ...any) int64 {
	r, err := q.Exec(text, args...)
	must(err)
	n, err := r.RowsAffected()
	must(err)
	return n
}
func scan(row interface{ Scan(...any) error }, values ...any) bool {
	err := row.Scan(values...)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	must(err)
	return true
}
func rows(q queryer, visit func(*sql.Rows), text string, args ...any) {
	rs, err := q.Query(text, args...)
	must(err)
	defer rs.Close()
	for rs.Next() {
		visit(rs)
	}
	must(rs.Err())
}
func count(q queryer, text string, args ...any) (n int) { scan(q.QueryRow(text, args...), &n); return }
func (s *Server) unix() int64                           { return s.now().Unix() }
func date(t int64) string                               { return time.Unix(t, 0).UTC().Format(timestamp) }
func secret(n int) string                               { return raw64.EncodeToString(randBytes(n)) }
func randBytes(n int) []byte                            { b := make([]byte, n); rand.Read(b); return b }
func accountID() string {
	return "acc_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(randBytes(13))[:20])
}
func hash(v string) string { h := sha256.Sum256([]byte(v)); return hex.EncodeToString(h[:]) }
func mac(key []byte, message string) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = io.WriteString(h, message)
	return h.Sum(nil)
}
func jsonText(v any) string { b, err := json.Marshal(v); must(err); return string(b) }
func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, jsonText(v)+"\n")
}
func decode(r *http.Request, v any) {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		fail(400, "invalid_request", "Invalid JSON body")
	}
}

type fault struct {
	status        int
	code, message string
}

func (f fault) Error() string { return f.code + ": " + f.message }

// caught turns a fault into the error of a function the command line calls.
func caught(err *error) {
	switch p := recover().(type) {
	case nil:
	case error:
		*err = p
	default:
		panic(p)
	}
}

func fail(status int, code, message string) { panic(fault{status, code, message}) }
func forbidden()                            { fail(403, "forbidden", "This operation is not allowed") }
func notFound()                             { fail(404, "not_found", "Not found") }
func oauthFail(w http.ResponseWriter, status int, code, message string) {
	respond(w, status, map[string]string{"error": code, "error_description": message})
}

// receive gives the client d to send the body (0: what the server gives), and
// after that no limit. The limit must end with the body: the server keeps
// reading to notice a client that left, and a read that times out cancels the
// connection, with this request (a long poll, a stream) and every later one.
func receive(w http.ResponseWriter, r *http.Request, d time.Duration) {
	control := http.NewResponseController(w)
	if r.Body == nil || r.Body == http.NoBody {
		_ = control.SetReadDeadline(time.Time{})
		return
	}
	if d > 0 {
		_ = control.SetReadDeadline(time.Now().Add(d))
	}
	r.Body = &receivedBody{r.Body, control}
}

type receivedBody struct {
	io.ReadCloser
	control *http.ResponseController
}

func (b *receivedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		_ = b.control.SetReadDeadline(time.Time{})
	}
	return n, err
}

// Handler serves the pages, the account API and every company.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 250*time.Millisecond)
		defer cancel()
		var ok int
		if err := s.readDB.QueryRowContext(ctx, "SELECT 1 FROM sqlite_schema LIMIT 1").Scan(&ok); err != nil {
			fail(503, "temporarily_unavailable", "Database unavailable")
		}
		commit, built := megamind.Version()
		health := map[string]any{"status": "ok", "version": commit, "built_at": built}
		if n := s.auditPurgeErrors.Load(); n > 0 {
			health["audit_purge_errors_total"] = n
		}
		respond(w, 200, health)
	})
	if len(s.MailHookKey) > 0 {
		mux.HandleFunc("POST /webhooks/resend", s.receiveMailEvent)
	}
	s.identityRoutes(mux)
	s.agentRoutes(mux)
	s.companyRoutes(mux)
	s.personalRoutes(mux)
	s.webRoutes(mux)
	s.passwordRoutes(mux)
	s.releaseRoutes(mux)
	if s.GitHub != nil {
		s.githubRoutes(mux)
	}
	cop := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		// mm 0.4+ sends Megamind-Mm-Version and updates itself at once
		// when its version is below this (node/cmd/mm/update.go).
		if min := os.Getenv("MEGAMIND_MM_MIN_VERSION"); mmVersion.MatchString(min) {
			w.Header().Set("Megamind-Min-Mm", min)
		}
		defer func() {
			if p := recover(); p != nil {
				f, ok := p.(fault)
				switch {
				case !ok:
					log.Printf("request failed: %v", p)
					respond(w, 500, map[string]string{"error": "internal_error", "message": "Internal server error"})
				case s.webError(w, r, f):
				case strings.HasSuffix(r.URL.Path, "/token") || strings.HasSuffix(r.URL.Path, "/register"):
					oauthFail(w, f.status, f.code, f.message)
				default:
					respond(w, f.status, map[string]string{"error": f.code, "message": f.message})
				}
			}
		}()
		if r.URL.Path != "/api/health" && !megamind.Secure(r) {
			const message = "Use the server's https address. Behind a proxy, set MEGAMIND_TRUSTED_PROXY_CIDRS"
			if companyPath(r.URL.Path) != "" { // the error shape of the company routes
				respond(w, 403, map[string]any{"error": map[string]string{"code": "forbidden", "message": message}})
				return
			}
			fail(403, "https_required", message)
		}
		// A bearer never comes from another site by itself; a cookie does.
		if r.Header.Get("Authorization") == "" && cop.Check(r) != nil {
			fail(403, "cross_origin", "Cross-origin request refused")
		}
		if badReleasePath(r.URL.Path) {
			notFound()
		}
		if slug := companyPath(r.URL.Path); slug != "" {
			receive(w, r, 0) // attachments: the server's own limit
			s.serveCompany(w, r, slug)
			return
		}
		control := http.NewResponseController(w)
		wait, limit := s.bodyTimeout, int64(32<<10)
		skill := strings.HasPrefix(r.URL.Path, skillWritePath)
		if skill {
			wait, limit = skillWriteTime, skillWriteBody
		}
		receive(w, r, wait)
		_ = control.SetWriteDeadline(time.Now().Add(wait + 30*time.Second))
		mcp := s.agentPath(r.URL.Path)
		if mcp { // an upload comes in pieces of 256 KiB
			limit = 512 << 10
		}
		if s.GitHub != nil && r.Method == http.MethodPost && r.URL.Path == "/github/webhook" {
			limit = 4 << 20
		}
		if r.Method == http.MethodPost && personalPath(r.URL.Path) && strings.HasSuffix(r.URL.Path, "/result") {
			limit = personalMaxResult + 64<<10
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		// Personal routes, the agents' calls and the upload of a skill may wait; they take a request
		// slot only around their own database work. A download is long and has slots of its own.
		if r.URL.Path != "/api/health" && !personalPath(r.URL.Path) && !mcp && !skill && !strings.HasPrefix(r.URL.Path, "/mm/") {
			defer admit(s.requestSlots)()
		}
		// The browser gets a way back; leave API errors alone.
		if r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") {
			if _, pattern := mux.Handler(r); pattern == "" {
				htmlHeaders(w)
				w.WriteHeader(http.StatusNotFound)
				render(w, "missing", nil)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}
