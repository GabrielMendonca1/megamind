package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"
)

// rotatingSite rotates the refresh token on every use and, like the real
// site, revokes the family when a spent token comes back (no grace here).
type rotatingSite struct {
	mu       sync.Mutex
	current  string
	n        int
	spent    map[string]bool
	revoked  bool
	reuses   int
	refreshs int
	delay    time.Duration
}

func (s *rotatingSite) serve(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if r.URL.Path != "/token" || r.PostForm.Get("grant_type") != "refresh_token" {
		w.WriteHeader(404)
		return
	}
	time.Sleep(s.delay)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshs++
	token := r.PostForm.Get("refresh_token")
	if s.spent[token] {
		s.reuses++
		s.revoked = true
	}
	if s.revoked || token != s.current {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Invalid or expired grant"}`))
		return
	}
	s.spent[token] = true
	s.n++
	s.current = "refresh-" + strconv.Itoa(s.n)
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access-" + strconv.Itoa(s.n), "refresh_token": s.current, "expires_in": 900})
}

// rotationBroker opens a broker on dbPath, as one process of a deploy would.
func rotationBroker(t testing.TB, dbPath, site string) *broker {
	t.Helper()
	cfgJSON, _ := json.Marshal([]company{{ID: "arca", Label: "ARCA", Issuer: "http://127.0.0.1:1", Prefix: "/api/arca", MCP: "http://127.0.0.1:1/api/arca/mcp"}})
	for k, v := range map[string]string{"BROKER_PUBLIC_URL": "https://broker.example/megamind", "BROKER_ENCRYPTION_KEY": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)),
		"BROKER_COMPANIES_JSON": string(cfgJSON), "BROKER_SITE_ISSUER": site, "BROKER_DB": dbPath} {
		os.Setenv(k, v)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newBroker(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func seedAccount(t *testing.T, b *broker, refresh string) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{`INSERT INTO clients(id,name,redirects,refresh) VALUES('duet','Duet','[]',1)`,
		`INSERT INTO grants(id,client,expires) VALUES('g1','duet',` + strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10) + `)`} {
		if _, err := b.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	sealed, err := b.sealAccount("g1", accountLink{Access: "access-0", Refresh: refresh, Expires: time.Now().Add(-time.Minute), Account: "acct", Email: "g@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.ExecContext(ctx, `INSERT INTO account_links(grant_id,sealed) VALUES('g1',?)`, sealed); err != nil {
		t.Fatal(err)
	}
}

// TestAccountRotationChild is one broker process of
// TestAccountRotationTwoProcesses; it runs only when that test starts it.
func TestAccountRotationChild(t *testing.T) {
	if os.Getenv("BROKER_ROTATION_CHILD") != "1" {
		t.Skip("child process of TestAccountRotationTwoProcesses")
	}
	b := rotationBroker(t, os.Getenv("BROKER_ROTATION_DB"), os.Getenv("BROKER_ROTATION_SITE"))
	defer b.db.Close()
	for i := 0; i < 15; i++ {
		// force: the access token was refused, as after a site 401.
		if _, err := b.accountAccess(context.Background(), "g1", true); err != nil {
			t.Fatalf("rotation %d: %v", i, err)
		}
	}
}

// Two broker processes on one database (an upgrade that overlaps, or a
// restart racing a request) renew the same site link at the same time: the
// site never sees a spent token, the family survives and the database keeps
// the token the site issued last.
func TestAccountRotationTwoProcesses(t *testing.T) {
	site := &rotatingSite{current: "refresh-0", spent: map[string]bool{}, delay: 5 * time.Millisecond}
	srv := httptest.NewServer(http.HandlerFunc(site.serve))
	defer srv.Close()
	dbPath := t.TempDir() + "/broker.sqlite"
	seed := rotationBroker(t, dbPath, srv.URL)
	seedAccount(t, seed, "refresh-0")
	seed.db.Close()

	children := make([]*exec.Cmd, 2)
	outputs := make([]*bytes.Buffer, 2)
	for i := range children {
		cmd := exec.Command(os.Args[0], "-test.run=^TestAccountRotationChild$", "-test.count=1")
		cmd.Env = append(os.Environ(), "BROKER_ROTATION_CHILD=1", "BROKER_ROTATION_DB="+dbPath, "BROKER_ROTATION_SITE="+srv.URL)
		outputs[i] = &bytes.Buffer{}
		cmd.Stdout, cmd.Stderr = outputs[i], outputs[i]
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		children[i] = cmd
	}
	for i, cmd := range children {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("process %d: %v\n%s", i, err, outputs[i])
		}
	}
	site.mu.Lock()
	defer site.mu.Unlock()
	if site.reuses != 0 || site.revoked || site.refreshs < 2 {
		t.Fatalf("site saw reuses=%d revoked=%v refreshs=%d", site.reuses, site.revoked, site.refreshs)
	}
	check := rotationBroker(t, dbPath, srv.URL)
	defer check.db.Close()
	link, err := check.getAccount(context.Background(), "g1")
	if err != nil || link.Refresh != site.current || link.Revoked {
		t.Fatalf("saved link %+v (%v), site current %s", link, err, site.current)
	}
}

// A caller that leaves mid-rotation does not lose the rotated token.
func TestAccountRotationSurvivesCancel(t *testing.T) {
	site := &rotatingSite{current: "refresh-0", spent: map[string]bool{}, delay: 200 * time.Millisecond}
	srv := httptest.NewServer(http.HandlerFunc(site.serve))
	defer srv.Close()
	b := rotationBroker(t, t.TempDir()+"/broker.sqlite", srv.URL)
	defer b.db.Close()
	seedAccount(t, b, "refresh-0")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _ = b.accountAccess(ctx, "g1", false)
	b.rotations.Wait()
	link, err := b.getAccount(context.Background(), "g1")
	if err != nil || link.Refresh != "refresh-1" {
		t.Fatalf("rotated token lost: %+v %v", link, err)
	}
	if _, err := b.accountAccess(context.Background(), "g1", true); err != nil || site.reuses != 0 {
		t.Fatalf("next rotation: %v reuses=%d", err, site.reuses)
	}
}

// After invalid_grant the link is revoked: its token is never presented again.
func TestAccountRotationInvalidGrant(t *testing.T) {
	site := &rotatingSite{current: "refresh-other", spent: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(site.serve))
	defer srv.Close()
	b := rotationBroker(t, t.TempDir()+"/broker.sqlite", srv.URL)
	defer b.db.Close()
	seedAccount(t, b, "refresh-stale")
	for i := 0; i < 3; i++ {
		if _, err := b.accountAccess(context.Background(), "g1", true); !errors.Is(err, errAccountRevoked) {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if site.refreshs != 1 {
		t.Fatal(fmt.Sprintf("stale token presented %d times", site.refreshs))
	}
	link, _ := b.getAccount(context.Background(), "g1")
	if !link.Revoked || link.Refresh != "" {
		t.Fatalf("link not revoked: %+v", link)
	}
}

// Shutdown refuses new rotations and waits for the one in flight.
func TestAccountRotationShutdown(t *testing.T) {
	site := &rotatingSite{current: "refresh-0", spent: map[string]bool{}, delay: 100 * time.Millisecond}
	srv := httptest.NewServer(http.HandlerFunc(site.serve))
	defer srv.Close()
	b := rotationBroker(t, t.TempDir()+"/broker.sqlite", srv.URL)
	defer b.db.Close()
	seedAccount(t, b, "refresh-0")
	done := make(chan error, 1)
	go func() { _, err := b.accountAccess(context.Background(), "g1", false); done <- err }()
	time.Sleep(30 * time.Millisecond)
	b.stopRotations()
	b.rotations.Wait()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := b.accountAccess(context.Background(), "g1", true); err == nil {
		t.Fatal("rotation started after shutdown")
	}
	if link, _ := b.getAccount(context.Background(), "g1"); link.Refresh != site.current {
		t.Fatalf("saved %s, site %s", link.Refresh, site.current)
	}
}
