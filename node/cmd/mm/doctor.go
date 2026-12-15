package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
)

// Readiness states of mm doctor. A sign-in alone, a company missing from
// the account, or a stopped mm never count as connected: only an enrolled
// device with a live stream in a running mm is "ready".
const (
	stateSignedOut     = "signed_out"     // no usable session on this computer
	stateSigningIn     = "signing_in"     // a sign-in is still finishing
	stateDaemonStopped = "daemon_stopped" // signed in, mm not running
	statePersonal      = "personal"       // signed in, no company: personal use
	stateNotMember     = "not_member"     // --company names a company the account lacks
	statePending       = "pending"        // the company is confirming the access
	stateLinkRequired  = "link_required"  // an owner must review the profile link
	stateFailed        = "failed"         // connecting failed; see reason
	stateNotEnrolled   = "not_enrolled"   // member, this computer not connected yet
	stateConnecting    = "connecting"     // enrolled, live connection not up yet
	stateReady         = "ready"          // enrolled and connected
)

// Next actions, for programs; message is the human sentence.
const (
	actionNone         = "none"
	actionSignIn       = "sign_in"
	actionWait         = "wait"
	actionStartDaemon  = "start_daemon"
	actionSync         = "sync"
	actionAskOwner     = "ask_owner"
	actionAcceptInvite = "accept_invite"
)

// doctorReport is mm doctor --json. It carries states, actions and short
// reason codes only: no tokens, e-mails, device ids or local paths.
type doctorReport struct {
	State     string          `json:"state"`
	Action    string          `json:"action"`
	Message   string          `json:"message"`
	Command   string          `json:"command,omitempty"`
	Company   string          `json:"company,omitempty"`
	Version   string          `json:"version"`
	Daemon    doctorDaemon    `json:"daemon"`
	SignedIn  bool            `json:"signed_in"`
	Companies []doctorCompany `json:"companies"`
	// Sync is set by mm sync: the outcome of the sync it requested.
	Sync *doctorSync `json:"sync,omitempty"`
}

type doctorDaemon struct {
	Running bool   `json:"running"`
	Version string `json:"version,omitempty"`
}

type doctorSync struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
}

type doctorCompany struct {
	Slug           string `json:"slug"`
	Name           string `json:"name"`
	State          string `json:"state"`
	Action         string `json:"action"`
	Message        string `json:"message"`
	Command        string `json:"command,omitempty"`
	Enrolled       bool   `json:"enrolled"`
	DirectoryState string `json:"directory_state,omitempty"`
	Stream         string `json:"stream,omitempty"`
	Pass           bool   `json:"pass,omitempty"`
	// Reason is a short code for a failure (e.g. not_a_member); Detail is
	// mm's technical cause (route, HTTP status, hub code).
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// doctorInput is what mm knows: daemon reachability, status and companies.
type doctorInput struct {
	daemonUp  bool
	status    engine.StatusView
	companies []engine.CompanyView
	company   string
}

// errNotReady makes mm doctor exit 2 after printing a valid report.
var errNotReady = errors.New("not ready")

func runDoctor(layout paths.Layout, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	company := fs.String("company", "", "check one company (slug)")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errors.New("usage: mm doctor [--company SLUG] [--json]")
	}
	in, err := readDoctorInput(layout)
	if err != nil {
		return err
	}
	in.company = *company
	return emitDoctor(out, diagnose(in), *asJSON)
}

// runSync asks for a sync now (retrying companies waiting on a schedule)
// and prints the resulting readiness.
func runSync(layout paths.Layout, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	company := fs.String("company", "", "report one company (slug)")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errors.New("usage: mm sync [--company SLUG] [--json]")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var syncErr error
	var in doctorInput
	if c, err := api.Dial(layout); err == nil {
		syncErr = c.Do(ctx, http.MethodPost, "/v1/sync", nil, nil)
		if in, err = daemonDoctorInput(ctx, c); err != nil {
			return err
		}
	} else {
		l, err := inProcess(layout, "")
		if err != nil {
			return err
		}
		defer l.close()
		syncErr = l.e.SyncNow(ctx)
		in = doctorInput{status: l.e.Status(), companies: l.e.Companies()}
	}
	in.company = *company
	r := diagnose(in)
	r.Sync = syncOutcome(syncErr)
	return emitDoctor(out, r, *asJSON)
}

// syncOutcome keeps per-company failures out of the summary: each company
// already reports its own state.
func syncOutcome(err error) *doctorSync {
	var inc *engine.SyncIncompleteError
	var apiErr *api.Error
	switch {
	case err == nil, errors.As(err, &inc):
		return &doctorSync{OK: true}
	case errors.As(err, &apiErr) && strings.HasPrefix(apiErr.Message, "Megamind company sync incomplete"):
		return &doctorSync{OK: true}
	case errors.Is(err, engine.ErrSignedOut) || errors.As(err, &apiErr) && apiErr.Message == engine.ErrSignedOut.Error():
		return &doctorSync{OK: false, Message: "Signed out: run mm login."}
	case errors.Is(err, engine.ErrNoSite):
		return &doctorSync{OK: false, Message: "No Megamind site is configured: run mm login --site URL."}
	}
	return &doctorSync{OK: false, Message: "Could not reach Megamind to sync now; mm keeps trying in the background."}
}

func readDoctorInput(layout paths.Layout) (doctorInput, error) {
	if c, err := api.Dial(layout); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if in, err := daemonDoctorInput(ctx, c); err == nil {
			return in, nil
		}
	}
	// No daemon (or it does not answer): read the last known state.
	e, err := openEngine(layout, "", false)
	if err != nil {
		return doctorInput{}, err
	}
	return doctorInput{status: e.Status(), companies: e.Companies()}, nil
}

func daemonDoctorInput(ctx context.Context, c *api.Client) (doctorInput, error) {
	in := doctorInput{daemonUp: true}
	if err := c.Do(ctx, http.MethodGet, "/v1/status", nil, &in.status); err != nil {
		return in, err
	}
	if err := c.Do(ctx, http.MethodGet, "/v1/companies", nil, &in.companies); err != nil {
		return in, err
	}
	return in, nil
}

func emitDoctor(out io.Writer, r doctorReport, asJSON bool) error {
	var err error
	if asJSON {
		err = writeJSON(out, r)
	} else {
		err = printDoctor(out, r)
	}
	if err != nil {
		return err
	}
	if r.State != stateReady && r.State != statePersonal {
		return errNotReady
	}
	return nil
}

// diagnose turns what mm knows into one state and one next action.
func diagnose(in doctorInput) doctorReport {
	r := doctorReport{Version: engine.Version, Daemon: doctorDaemon{Running: in.daemonUp}, SignedIn: in.status.SignedIn && in.status.Account != nil,
		Companies: []doctorCompany{}, Company: in.company}
	if in.daemonUp {
		r.Daemon.Version = in.status.Version
	}
	set := func(state, action, message, command string) {
		r.State, r.Action, r.Message, r.Command = state, action, message, command
	}
	if !r.SignedIn {
		if in.daemonUp && in.status.Login.State == "pending" {
			set(stateSigningIn, actionWait, "Finish signing in in the browser.", "")
		} else {
			set(stateSignedOut, actionSignIn, "Not signed in to Megamind on this computer.", "mm login")
		}
		return r
	}
	for _, c := range in.companies {
		if in.company == "" || c.Slug == in.company {
			r.Companies = append(r.Companies, classify(c, in.daemonUp, in.status.Streams))
		}
	}
	if in.company != "" {
		if len(r.Companies) == 0 {
			set(stateNotMember, actionAcceptInvite, fmt.Sprintf("This account has no access to %q. Open the invite link with this same account (mm accounts shows which one is active), then run mm sync.", in.company), "mm sync")
			if !in.daemonUp {
				r.Message += " mm is not running, so this list may be out of date."
			}
			return r
		}
		c := r.Companies[0]
		set(c.State, c.Action, c.Message, c.Command)
		return r
	}
	if !in.daemonUp {
		set(stateDaemonStopped, actionStartDaemon, "mm is not running on this computer: companies do not connect or stay in sync. Open the Megamind app or run mm daemon.", "mm daemon")
		return r
	}
	if len(r.Companies) == 0 {
		set(statePersonal, actionAcceptInvite, "Signed in, without a company: personal projects work. To join a team, open its invite link with this account, accept it, then run mm sync.", "")
		return r
	}
	worst := r.Companies[0]
	for _, c := range r.Companies[1:] {
		if severity[c.State] > severity[worst.State] {
			worst = c
		}
	}
	if worst.State == stateReady {
		n := len(r.Companies)
		set(stateReady, actionNone, fmt.Sprintf("Connected to %d %s.", n, plural(n, "company", "companies")), "")
		return r
	}
	set(worst.State, worst.Action, worst.Name+": "+worst.Message, worst.Command)
	return r
}

// severity orders company states for the summary: the one needing a person
// first, then what mm cannot fix alone, then what only needs time.
var severity = map[string]int{stateReady: 0, stateConnecting: 1, statePending: 2, stateNotEnrolled: 3, stateDaemonStopped: 4, stateFailed: 5, stateLinkRequired: 6}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

var hubCode = regexp.MustCompile(`\(\d{3} ([a-z_]+)`)

// classify is the readiness of one company on this computer.
func classify(c engine.CompanyView, daemonUp bool, streams map[string]string) doctorCompany {
	stream := c.Stream
	if stream == "" && streams != nil {
		stream = streams[c.Slug]
	}
	d := doctorCompany{Slug: c.Slug, Name: c.Name, Enrolled: c.Enrolled, DirectoryState: c.DirectoryState, Stream: stream, Pass: c.ExpiresAt != nil, Detail: c.SyncError}
	if d.Name == "" {
		d.Name = c.Slug
	}
	if m := hubCode.FindStringSubmatch(c.SyncError); m != nil {
		d.Reason = m[1]
	}
	set := func(state, action, message, command string) {
		d.State, d.Action, d.Message, d.Command = state, action, message, command
	}
	// A device can be left in the local cache after a directory conflict.
	// The explicit block takes precedence over even a cached live stream.
	if c.Enrolled && c.DirectoryState != "link_required" && c.DirectoryState != "failed" {
		switch {
		case !daemonUp:
			set(stateDaemonStopped, actionStartDaemon, "mm is not running, so this computer is not connected. Open the Megamind app or run mm daemon.", "mm daemon")
		case stream == "sse":
			set(stateReady, actionNone, "Connected.", "")
			if c.DirectoryState == "pending" {
				d.Message = "Connected. The company is still applying a recent membership change."
			}
		case stream == "denied":
			d.Reason = "denied"
			set(stateFailed, actionSync, "The company refused this computer. mm is checking your membership; run mm sync to check now.", "mm sync")
		default:
			set(stateConnecting, actionWait, "Connecting… mm keeps trying. If this lasts, check the network, then run mm sync.", "mm sync")
		}
		return d
	}
	switch c.DirectoryState {
	case "pending":
		set(statePending, actionWait, "Invite accepted. The company is still confirming your access; mm connects on its own when it is done.", "")
	case "link_required":
		set(stateLinkRequired, actionAskOwner, "The company already has a profile with your e-mail that must be linked to this account. Ask a company owner to review the link; mm connects after the review (run mm sync to check at once).", "")
	case "failed":
		d.Reason = "delivery_failed"
		set(stateFailed, actionSync, "The company could not confirm your access yet. Run mm sync to try again; if it keeps failing, ask a company owner.", "mm sync")
	default:
		switch {
		case c.SyncError == "":
			if daemonUp {
				set(stateNotEnrolled, actionSync, "This computer is not connected to the company yet. mm does it on its own; run mm sync to do it now.", "mm sync")
			} else {
				set(stateNotEnrolled, actionStartDaemon, "This computer is not connected to the company, and mm is not running. Open the Megamind app or run mm daemon.", "mm daemon")
			}
		case d.Reason == "not_a_member":
			set(stateFailed, actionAskOwner, "The company has not recognized this account yet. If you just accepted the invite, wait a minute; otherwise ask a company owner to check your access.", "")
		default:
			set(stateFailed, actionSync, "Could not connect this computer to the company. mm retries on its own; run mm sync to try now.", "mm sync")
		}
	}
	return d
}

var stateLabel = map[string]string{
	stateReady: "ready", stateConnecting: "connecting", statePending: "waiting for the company", stateLinkRequired: "link review needed",
	stateFailed: "failed", stateNotEnrolled: "not connected", stateDaemonStopped: "mm not running",
}

func printDoctor(out io.Writer, r doctorReport) error {
	mark := "!"
	if r.State == stateReady || r.State == statePersonal {
		mark = "✓"
	}
	fmt.Fprintf(out, "%s %s\n", mark, r.Message)
	if r.Command != "" {
		fmt.Fprintf(out, "  Next: %s\n", r.Command)
	}
	if r.Sync != nil && !r.Sync.OK {
		fmt.Fprintf(out, "  Sync: %s\n", r.Sync.Message)
	}
	daemon := "not running"
	if r.Daemon.Running {
		daemon = "running"
		if r.Daemon.Version != "" && r.Daemon.Version != r.Version {
			daemon += " (version " + r.Daemon.Version + "; restart it to use " + r.Version + ")"
		}
	}
	fmt.Fprintf(out, "\nmm %s, background service %s\n", r.Version, daemon)
	if len(r.Companies) > 0 {
		fmt.Fprintln(out, "Companies:")
	}
	for _, c := range r.Companies {
		label := stateLabel[c.State]
		if label == "" {
			label = c.State
		}
		fmt.Fprintf(out, "  %-20s %s\n", c.Slug, label)
		if c.State != stateReady && !strings.HasSuffix(r.Message, c.Message) {
			fmt.Fprintf(out, "  %-20s %s\n", "", c.Message)
		}
	}
	if r.State != stateReady && r.State != statePersonal && r.State != stateSignedOut {
		fmt.Fprintln(out, "\nDetails for support: mm doctor --json")
	}
	return nil
}
