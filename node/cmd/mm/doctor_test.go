package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/fake"
	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
	"megamind/node/internal/vault"
)

const docAcc = "acc_aaaaaaaaaaaaaaaaaaaa"

func signedIn() engine.StatusView {
	return engine.StatusView{SignedIn: true, Version: engine.Version, Account: &remote.Identity{ID: docAcc, Email: "person@example.test"}}
}

func TestDiagnoseStates(t *testing.T) {
	exp := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		name      string
		in        doctorInput
		state     string
		action    string
		companies []string // per-company states
	}{
		{"never signed in", doctorInput{daemonUp: true}, stateSignedOut, actionSignIn, nil},
		{"signed out by the site keeps nothing connected", doctorInput{daemonUp: true, status: engine.StatusView{Account: &remote.Identity{ID: docAcc}},
			companies: []engine.CompanyView{{Slug: "acme", Enrolled: true, Stream: "sse"}}}, stateSignedOut, actionSignIn, nil},
		{"sign-in finishing", doctorInput{daemonUp: true, status: engine.StatusView{Login: engine.LoginStatus{State: "pending"}}}, stateSigningIn, actionWait, nil},
		{"personal", doctorInput{daemonUp: true, status: signedIn()}, statePersonal, actionAcceptInvite, nil},
		{"daemon stopped is never connected", doctorInput{status: signedIn(), companies: []engine.CompanyView{{Slug: "acme", Enrolled: true}}},
			stateDaemonStopped, actionStartDaemon, []string{stateDaemonStopped}},
		{"ready", doctorInput{daemonUp: true, status: signedIn(), companies: []engine.CompanyView{{Slug: "acme", Enrolled: true, Stream: "sse"}}},
			stateReady, actionNone, []string{stateReady}},
		{"enrolled but stream not up", doctorInput{daemonUp: true, status: signedIn(), companies: []engine.CompanyView{{Slug: "acme", Enrolled: true, Stream: "polling"}}},
			stateConnecting, actionWait, []string{stateConnecting}},
		{"hub refused device", doctorInput{daemonUp: true, status: signedIn(), companies: []engine.CompanyView{{Slug: "acme", Enrolled: true, Stream: "denied"}}},
			stateFailed, actionSync, []string{stateFailed}},
		{"company refused", doctorInput{daemonUp: true, status: signedIn(), companies: []engine.CompanyView{{Slug: "acme",
			SyncError: "register this computer: Megamind request failed: POST /api/me/companies/acme/devices (403 not_a_member)"}}},
			stateFailed, actionAskOwner, []string{stateFailed}},
		{"not enrolled yet", doctorInput{daemonUp: true, status: signedIn(), companies: []engine.CompanyView{{Slug: "acme"}}},
			stateNotEnrolled, actionSync, []string{stateNotEnrolled}},
		{"two companies: blocked one leads, ready one unaffected", doctorInput{daemonUp: true, status: signedIn(), companies: []engine.CompanyView{
			{Slug: "acme", Enrolled: true, Stream: "sse"}, {Slug: "beta", SyncError: "register this computer: Megamind request failed: POST /api/me/companies/beta/devices (403 not_a_member)"}}},
			stateFailed, actionAskOwner, []string{stateReady, stateFailed}},
		{"--company picks one", doctorInput{daemonUp: true, status: signedIn(), company: "acme", companies: []engine.CompanyView{
			{Slug: "acme", Enrolled: true, Stream: "sse"}, {Slug: "beta", SyncError: "register this computer: Megamind request failed: POST /api/me/companies/beta/devices (403 not_a_member)"}}},
			stateReady, actionNone, []string{stateReady}},
		{"--company absent is not connected", doctorInput{daemonUp: true, status: signedIn(), company: "gamma", companies: []engine.CompanyView{
			{Slug: "acme", Enrolled: true, Stream: "sse"}}}, stateNotMember, actionAcceptInvite, nil},
		{"space pass", doctorInput{daemonUp: true, status: signedIn(), companies: []engine.CompanyView{{Slug: "guest", Enrolled: true, Stream: "sse", ExpiresAt: &exp}}},
			stateReady, actionNone, []string{stateReady}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := diagnose(tc.in)
			if r.State != tc.state || r.Action != tc.action || r.Message == "" {
				t.Fatalf("diagnose = %s/%s %q, want %s/%s", r.State, r.Action, r.Message, tc.state, tc.action)
			}
			var got []string
			for _, c := range r.Companies {
				got = append(got, c.State)
				if c.Message == "" || c.Action == "" {
					t.Fatalf("company %s lacks message/action: %+v", c.Slug, c)
				}
			}
			if strings.Join(got, ",") != strings.Join(tc.companies, ",") {
				t.Fatalf("companies %v, want %v", got, tc.companies)
			}
		})
	}
}

// startDaemon runs a real engine and local API for MEGAMIND_HOME, wired to
// the fake site, so the CLI talks to it as to a running mm.
func startDaemon(t *testing.T, site *fake.Server) (*engine.Engine, paths.Layout) {
	t.Helper()
	t.Setenv("MEGAMIND_HOME", t.TempDir())
	t.Setenv("MEGAMIND_VAULT", "file")
	layout, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(engine.Options{Layout: layout, Vault: vault.NewFile(layout.VaultFile()), HTTP: site.Client(), Site: site.URL, Logf: t.Logf,
		Hostname: "test-host", Browser: func(u string) error { go func() { _ = site.Authorize(docAcc, u) }(); return nil }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	srv := &api.Server{E: e, Layout: layout, Context: ctx}
	if _, err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() {
		cancel()
		sctx, c := context.WithTimeout(context.Background(), time.Second)
		defer c()
		srv.Shutdown(sctx)
	})
	return e, layout
}

func doctorJSON(t *testing.T, args ...string) (doctorReport, error, string) {
	t.Helper()
	var out bytes.Buffer
	err := run(append(args, "--json"), &out)
	var r doctorReport
	if jerr := json.Unmarshal(out.Bytes(), &r); jerr != nil {
		t.Fatalf("%v: invalid JSON %q: %v (err %v)", args, out.String(), jerr, err)
	}
	return r, err, out.String()
}

// The CLI against a running mm: one company connects, the other refuses the
// account; doctor says so without secrets, sync does not insist, and once the
// access is fixed mm sync connects it without a new sign-in.
func TestDoctorAndSyncAgainstDaemon(t *testing.T) {
	site := fake.New()
	t.Cleanup(site.Close)
	site.Names["lumen"], site.Names["arca-test"] = "Lumen", "ARCA"
	site.Members[docAcc] = []string{"arca-test", "lumen"}
	site.SetHubUnknown(docAcc, "arca-test", true)
	e, layout := startDaemon(t, site)

	r, err, _ := doctorJSON(t, "doctor")
	if r.State != stateSignedOut || r.Command != "mm login" || !errors.Is(err, errNotReady) || !r.Daemon.Running {
		t.Fatalf("before sign-in: %+v %v", r, err)
	}

	_, done, err := e.StartLogin(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	var incomplete *engine.SyncIncompleteError
	if err := <-done; !errors.As(err, &incomplete) {
		t.Fatalf("a refused company is a warning, not a failed sign-in: %v", err)
	}
	e.Kick()
	go e.Run(t.Context())
	eventually := func(what string, f func() bool) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); !f(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s", what)
			}
		}
	}
	eventually("lumen stream", func() bool { return e.Status().Streams["lumen"] == "sse" })

	r, err, raw := doctorJSON(t, "doctor")
	if r.State != stateFailed || r.Action != actionAskOwner || !errors.Is(err, errNotReady) {
		t.Fatalf("doctor with a blocked company: %+v %v", r, err)
	}
	for _, secret := range []string{"@example.test", docAcc, "Bearer", "device_id", "config_path", "access_token", layout.Root} {
		if strings.Contains(raw, secret) {
			t.Fatalf("doctor JSON leaks %q: %s", secret, raw)
		}
	}
	r, err, _ = doctorJSON(t, "doctor", "--company", "lumen")
	if r.State != stateReady || err != nil {
		t.Fatalf("doctor --company lumen: %+v %v", r, err)
	}
	r, _, _ = doctorJSON(t, "doctor", "--company", "omni")
	if r.State != stateNotMember {
		t.Fatalf("doctor for a company the account lacks: %+v", r)
	}

	var out bytes.Buffer
	if err := run([]string{"companies"}, &out); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, "arca-test  ARCA  (creator, not enrolled") || !strings.Contains(s, "Ask a company owner to check your access") {
		t.Fatalf("mm companies: %q", s)
	}
	out.Reset()
	if err := run([]string{"companies", "--json"}, &out); err != nil || !strings.Contains(out.String(), `not_a_member`) {
		t.Fatalf("mm companies --json: %v %s", err, out.String())
	}

	tries := site.Count("register")
	for range 3 {
		r, _, _ = doctorJSON(t, "sync")
		if r.Sync == nil || !r.Sync.OK || r.State != stateFailed {
			t.Fatalf("mm sync while blocked: %+v", r)
		}
	}
	if site.Count("register") != tries {
		t.Fatal("mm sync must not insist right after a refusal")
	}
	out.Reset()
	err = run([]string{"doctor"}, &out)
	if s := out.String(); !errors.Is(err, errNotReady) || !strings.Contains(s, "ARCA: The company does not recognize this account") || strings.Contains(s, "Next:") || strings.Contains(s, "409") {
		t.Fatalf("human doctor: %v %q", err, s)
	}

	// The owner fixes the access. mm tries again when asked, not right away.
	site.SetHubUnknown(docAcc, "arca-test", false)
	eventually("mm sync connects arca-test", func() bool {
		r, _, _ := doctorJSON(t, "sync")
		return r.Companies[0].Slug == "arca-test" && r.Companies[0].Enrolled
	})
	eventually("arca stream", func() bool { return e.Status().Streams["arca-test"] == "sse" })
	r, err, _ = doctorJSON(t, "doctor")
	if r.State != stateReady || err != nil || len(r.Companies) != 2 {
		t.Fatalf("ready after recovery: %+v %v", r, err)
	}
}

// Without a running mm, doctor reads the last known state and never reports
// a company as connected.
func TestDoctorWithoutDaemon(t *testing.T) {
	site := fake.New()
	t.Cleanup(site.Close)
	site.Names["lumen"] = "Lumen"
	site.Members[docAcc] = []string{"lumen"}
	e, layout := startDaemon(t, site)
	_, done, err := e.StartLogin(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Simulate a stopped daemon: no api.json to dial.
	if err := os.Remove(layout.APIFile()); err != nil {
		t.Fatal(err)
	}
	r, err, _ := doctorJSON(t, "doctor")
	if r.State != stateDaemonStopped || r.Daemon.Running || r.Command != "mm daemon" || !errors.Is(err, errNotReady) {
		t.Fatalf("stopped daemon: %+v %v", r, err)
	}
	if len(r.Companies) != 1 || r.Companies[0].State != stateDaemonStopped {
		t.Fatalf("companies while stopped: %+v", r.Companies)
	}
}

// The refusal in a company row, as the daemon sends it.
func TestDoctorRefusedRow(t *testing.T) {
	var list []engine.CompanyView
	if err := json.Unmarshal([]byte(`[{"slug":"acme","name":"Acme","enrolled":false,"sync_error":"register this computer: Megamind request failed: POST /api/me/companies/acme/devices (403 not_a_member)"}]`), &list); err != nil {
		t.Fatal(err)
	}
	r := diagnose(doctorInput{daemonUp: true, status: signedIn(), companies: list})
	if r.State != stateFailed || r.Companies[0].Reason != "not_a_member" || strings.Contains(r.Message, "403") {
		t.Fatalf("refused row: %+v", r)
	}
}

func TestSyncOutcome(t *testing.T) {
	for _, tc := range []struct {
		err error
		ok  bool
	}{
		{nil, true},
		{&engine.SyncIncompleteError{Detail: "acme: x"}, true},
		{&api.Error{Status: 502, Code: "sync_failed", Message: "Megamind company sync incomplete:\n  acme: x"}, true},
		{&api.Error{Status: 502, Code: "sync_failed", Message: engine.ErrSignedOut.Error()}, false},
		{errors.New("dial tcp: connection refused"), false},
	} {
		got := syncOutcome(tc.err)
		if got.OK != tc.ok || (!got.OK && (got.Message == "" || strings.Contains(got.Message, "dial tcp"))) {
			t.Errorf("syncOutcome(%v) = %+v", tc.err, got)
		}
	}
}

// The user opens the invitation link in their own browser. The local CLI must
// not send them to /app or require a second login.
func TestInviteLinkThenSync(t *testing.T) {
	site := fake.New()
	t.Cleanup(site.Close)
	site.Names["arca-test"] = "ARCA"
	site.Members[docAcc] = nil
	e, _ := startDaemon(t, site)
	_, done, err := e.StartLogin(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"doctor"}, {"doctor", "--company", "arca-test"}} {
		r, err, raw := doctorJSON(t, args...)
		if r.Action != actionAcceptInvite || strings.Contains(raw, "/app") || !strings.Contains(r.Message, "invite link") {
			t.Fatalf("direct invitation needed: %v, %+v", err, r)
		}
		if len(args) == 1 && (r.State != statePersonal || err != nil) {
			t.Fatal(r.State, err)
		}
		if len(args) > 1 && (r.State != stateNotMember || !errors.Is(err, errNotReady)) {
			t.Fatal(r.State, err)
		}
	}
	site.Lock(func() { site.Members[docAcc] = []string{"arca-test"} })
	r, err, raw := doctorJSON(t, "sync", "--company", "arca-test")
	if (err != nil && !errors.Is(err, errNotReady)) || !r.SignedIn || r.Sync == nil || !r.Sync.OK || len(r.Companies) != 1 || !r.Companies[0].Enrolled || strings.Contains(raw, "/app") || site.Count("register") != 1 {
		t.Fatalf("same login: %v, %+v", err, r)
	}
}
