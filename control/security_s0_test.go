package main

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"log"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSecurityS0AuthorizeRequiresConsent verifies S0.5: GET /authorize for
// megamind-app (loopback / custom scheme) must never silently mint an auth code;
// it must require a same-origin POST confirmation bound to the browser session.
func TestSecurityS0AuthorizeRequiresConsent(t *testing.T) {
	f := newFixture(t, nil)
	b := f.signIn(t, founderEmail)

	redirect := "http://127.0.0.1:43210/callback"
	w := f.request(b, "GET", "/authorize?"+authQuery(appClient, redirect).Encode(), "", "", "")
	status(t, w, 200)
	if loc := w.Header().Get("Location"); loc != "" {
		t.Fatalf("GET /authorize silently redirected to %q", loc)
	}
	if n := count(f.s.readDB, `SELECT count(*) FROM auth_codes`); n != 0 {
		t.Fatalf("GET /authorize minted %d auth codes without consent", n)
	}
	if !strings.Contains(w.Body.String(), redirect) {
		t.Fatalf("consent page did not display redirect URI %q", redirect)
	}

	// Forged/invalid consent token must fail 400.
	wBad := f.request(b, "POST", "/authorize", "", "application/x-www-form-urlencoded", url.Values{"consent": {"forged"}}.Encode())
	status(t, wBad, 400)
}

// TestSecurityS0GitHubUniqueOrgBinding verifies S0.4: the same GitHub org or
// installation cannot be bound to two different companies (enforced both in
// transaction guards and SQLite UNIQUE indexes).
func TestSecurityS0GitHubUniqueOrgBinding(t *testing.T) {
	f := newFixture(t, nil)
	f.s.write(func(tx *sql.Tx) {
		exec(tx, `INSERT INTO accounts VALUES('acc_s0test00000000000001','a@example.com','A')`)
		exec(tx, `INSERT INTO companies VALUES('arca','ARCA','active','https://arca.example','/api/arca','sec1',1,0,NULL)`)
		exec(tx, `INSERT INTO companies VALUES('omni','Omni','active','https://omni.example','/api/omni','sec2',1,0,NULL)`)
		exec(tx, `INSERT INTO company_github VALUES('arca','arca-tech-ltda',1001,9001,'acc_s0test00000000000001',100,1)`)
	})

	// Attempting to bind same org_id or installation_id to Omni must fail at DB level.
	_, err := f.s.db.Exec(`INSERT INTO company_github VALUES('omni','arca-tech-ltda',1001,9999,'acc_s0test00000000000001',101,1)`)
	if err == nil {
		t.Fatal("UNIQUE(org_id) failed to block duplicate GitHub org across companies")
	}
	_, err = f.s.db.Exec(`INSERT INTO company_github VALUES('omni','other-org',2002,9001,'acc_s0test00000000000001',101,1)`)
	if err == nil {
		t.Fatal("UNIQUE(installation_id) failed to block duplicate GitHub installation across companies")
	}
}

type lockedLog struct {
	sync.Mutex
	b strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) { l.Lock(); defer l.Unlock(); return l.b.Write(p) }
func (l *lockedLog) count(s string) int {
	l.Lock()
	defer l.Unlock()
	return strings.Count(l.b.String(), s)
}

// A failing wake-time query must not stop the worker: it logs, waits a
// bounded delay and tries again on the next pass.
func TestWorkerSurvivesWakeQueryFailure(t *testing.T) {
	f := newFixture(t, nil)
	logs := &lockedLog{}
	prev := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(prev) })
	f.s.readDB.Close()
	if d := f.s.nextWakeDelay(); d != wakeRetryDelay {
		t.Fatalf("nextWakeDelay = %s, want %s", d, wakeRetryDelay)
	}
	const failed = "next wake query failed"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.s.worker(ctx) }()
	waitFor := func(n int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for logs.count(failed) < n {
			if time.Now().After(deadline) {
				t.Fatalf("saw %d wake query failures, want %d", logs.count(failed), n)
			}
			select {
			case <-done:
				t.Fatal("worker exited")
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	waitFor(2) // the direct call above and the worker's initial delay
	for i := 3; i <= 5; i++ {
		f.s.kick()
		waitFor(i)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop after cancel")
	}
}

// A database holding two companies bound to one GitHub org or installation
// fails start-up with an error naming them, and keeps the rows.
func TestOpenSiteReportsDuplicateGitHubBindings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dup.db")
	_, key, _ := ed25519.GenerateKey(nil)
	_, sk, _ := ed25519.GenerateKey(nil)
	open := func() (*site, error) {
		return openSite(path, site{issuer: issuer, key: key, syncKey: sk, now: time.Now})
	}
	s, err := open()
	if err != nil {
		t.Fatal(err)
	}
	s.close()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DROP INDEX company_github_installation_unique`,
		`DROP INDEX company_github_org_unique`,
		`INSERT INTO accounts VALUES('acc_s0test00000000000001','a@example.com','A')`,
		`INSERT INTO companies VALUES('arca','ARCA','active','https://arca.example','/api/arca','sec1',1,0,NULL)`,
		`INSERT INTO companies VALUES('omni','Omni','active','https://omni.example','/api/omni','sec2',1,0,NULL)`,
		`INSERT INTO company_github VALUES('arca','arca-tech-ltda',1001,9001,'acc_s0test00000000000001',100,1)`,
		`INSERT INTO company_github VALUES('omni','arca-tech-ltda',1001,9002,'acc_s0test00000000000001',101,1)`,
	} {
		if _, err = db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	db.Close()
	if s, err = open(); err == nil {
		s.close()
		t.Fatal("openSite accepted duplicate GitHub org bindings")
	}
	for _, want := range []string{"arca, omni", "org 1001", "arca-tech-ltda", "disconnect", "previous version"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
	db, err = sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if n := count(db, `SELECT count(*) FROM company_github`); n != 2 {
		t.Fatalf("company_github has %d rows, want 2 untouched", n)
	}
}
