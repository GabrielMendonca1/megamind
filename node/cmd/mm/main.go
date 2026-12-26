// Command mm is the Megamind client daemon and CLI. It is the only
// implementation of the client protocol on a machine; the App talks to it
// through the local API and the Agent reads the files it writes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"megamind/node/internal/agentlogin"
	"megamind/node/internal/api"
	"megamind/node/internal/box"
	"megamind/node/internal/engine"
	"megamind/node/internal/fsx"
	"megamind/node/internal/localrun"
	"megamind/node/internal/mcp"
	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
	"megamind/node/internal/update"
	"megamind/node/internal/vault"
)

const usage = `mm — Megamind client

One account, with the companies of every Megamind server you sign in to
(docs/conta.md). mm alone shows it in one line with the next step.

Usage:
  mm                                     account, companies, integrations and the next step
  mm login [ADDRESS] [--no-browser]      sign in to a server (megamind.acme.com) in the browser;
                                         another address adds its companies to this account
  mm status [--json]                     account, companies, daemon state
  mm run (--heavy|--exclusive) [--timeout-ms N] [--wait-ms N] -- command [args...]
  mm top [--json]                        local heavy jobs and memory pressure (macOS)
  mm companies [--json]                  companies of the active account
  mm doctor [--company SLUG] [--json]    is this computer ready? one state and the next step
  mm sync [--company SLUG] [--json]      sync now (retries waiting companies) and show readiness
  mm map [--company SLUG] PROJECT FOLDER map a project to a local folder
  mm map [--company SLUG] --remove PROJECT
  mm map [--company SLUG] --base FOLDER  set the base folder ("home" target)
  mm onboard [--company SLUG] [--json] [--dry-run|--yes] [--scan-root DIR] | --undo PLAN_ID
  mm rotate COMPANY                      rotate the device bearer
  mm accounts [--json]                   accounts known on this computer
  mm usage login PROVIDER NAME           sign in to a new, named Agent account
  mm usage save PROVIDER NAME            name the current unsaved Agent login
  mm switch ACCOUNT                      make another signed-in account active
  mm logout [ADDRESS]                    leave one server, or all: revoke devices and remove Agent files
  mm home [ADDRESS|none]                 show or choose the server that receives your personal sessions;
                                         without one they stay on this computer
  mm daemon                              run the daemon and the local API
  mm mcp [--harness CLIENT] [--read-only] [--toolsets LIST]  serve MCP over stdio
  mm integrations [--json]               personal agents, Claude Code, Codex, Gemini, Antigravity, Muse, Pi: state
  mm integrations connect|disconnect NAME connect or disconnect one of them
  mm skills [--json]                     skills the companies give to their members' agents
  mm skills publish FOLDER [--company SLUG]   publish or replace one (owners)
  mm skills remove NAME [--company SLUG]
  mm teams [--json]                      the teams of your companies: state and spend
  mm teams stop                          close every team session here and turn all teams off
  mm setup [--client CLIENT] [--dry-run]  configure client MCP entries (same as connect, with a diff)
  mm stop                                stop the daemon of this root
  mm update [--check]                    install a newer mm now (the daemon also does it by itself)
  mm version

Environment:
  MEGAMIND_DIRECTORY_URL  server address, when mm login names none
  MEGAMIND_HOME           state root instead of ~/.config/megamind
  MEGAMIND_VAULT=file     use the 0600 file vault instead of the OS store
  MEGAMIND_AGENT_COMMAND  Agent executable for headless launches (default: pi --mode rpc)
  MEGAMIND_AUTO_UPDATE=0  do not check for and install new mm releases automatically
`

func main() {
	remote.ClientVersion = engine.Version // Megamind-Mm-Version on site and hub calls
	if err := run(os.Args[1:], os.Stdout); errors.Is(err, errNotReady) {
		os.Exit(2) // the report was printed; not ready yet
	} else if err != nil {
		fmt.Fprintln(os.Stderr, "mm:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	// These entry points need neither an account root nor the daemon lock.
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help", "help":
			fmt.Fprint(out, usage)
			return nil
		case "agent-host":
			return engine.RunAgentHost(os.Stdin)
		case "box":
			os.Exit(box.Main(args[1:]))
		case "top":
			return localrun.Top(args[1:], out)
		case "run", "run-exec":
			code, err := localrun.Command(args)
			if err != nil {
				fmt.Fprintln(os.Stderr, "mm:", err)
			}
			os.Exit(code)
		}
	}
	layout, err := paths.Resolve()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		return overview(layout, out)
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "usage":
		return agentlogin.Run(rest, out)
	case "version":
		fmt.Fprintln(out, engine.Version)
		return nil
	case "daemon":
		return daemon(layout, out)
	case "mcp":
		return runMCP(layout, rest, out)
	case "deliver":
		if err := runDeliver(layout, rest, out); errors.Is(err, errWake) {
			os.Exit(2)
		} else if err != nil {
			return err
		}
		return nil
	case "skills":
		return runSkills(layout, rest, out)
	case "teams":
		return runTeams(layout, rest, out)
	case "setup":
		return runSetup(layout, rest, out)
	case "integrations":
		return integrations(layout, rest, out)
	case "login":
		return login(layout, rest, out)
	case "status":
		return status(layout, rest, out)
	case "companies":
		return companies(layout, rest, out)
	case "doctor":
		return runDoctor(layout, rest, out)
	case "sync":
		return runSync(layout, rest, out)
	case "map":
		return mapFolder(layout, rest, out)
	case "onboard":
		return onboard(layout, rest, os.Stdin, out, os.Stderr)
	case "rotate":
		return rotate(layout, rest, out)
	case "logout":
		return logout(layout, rest, out)
	case "home":
		return home(layout, rest, out)
	case "accounts":
		return accounts(layout, rest, out)
	case "switch":
		return switchAccount(layout, rest, out)
	case "stop":
		return stopDaemon(layout, out)
	case "update":
		return runUpdate(layout, rest, out)
	}
	return fmt.Errorf("unknown command %q (mm help)", cmd)
}

// local holds an in-process engine and the state lock.
type local struct {
	e    *engine.Engine
	lock *fsx.Lock
}

func (l *local) close() { _ = l.lock.Unlock() }

func openEngine(layout paths.Layout, launcher bool) (*engine.Engine, error) {
	if err := fsx.ProtectDir(layout.Root); err != nil {
		return nil, err
	}
	if err := fsx.ProtectDir(layout.State); err != nil {
		return nil, err
	}
	v, err := vault.Open(layout)
	if err != nil {
		return nil, err
	}
	site := strings.TrimRight(os.Getenv("MEGAMIND_DIRECTORY_URL"), "/")
	opt := engine.Options{Layout: layout, Vault: v, Site: site, Logf: func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }}
	if launcher {
		opt.Launcher = &engine.Headless{Layout: layout}
		if desk := engine.FindHerdrCore(); desk != nil {
			opt.Desk = desk
		}
		idle, ok := engine.ParseChildIdleClose(os.Getenv("MEGAMIND_CHILD_IDLE_CLOSE"))
		if !ok {
			fmt.Fprintln(os.Stderr, "mm: ignoring invalid MEGAMIND_CHILD_IDLE_CLOSE (use 30m, 45 or off)")
		}
		opt.ChildIdleClose = idle
		opt.TurnTextWait = 3 * time.Second
	}
	return engine.New(opt)
}

// inProcess runs an engine here when no daemon owns the root.
func inProcess(layout paths.Layout) (*local, error) {
	if err := fsx.ProtectDir(layout.State); err != nil {
		return nil, err
	}
	lock, err := fsx.TryLock(layout.LockFile())
	if errors.Is(err, fsx.ErrLocked) {
		return nil, errors.New("another mm process owns this MEGAMIND_HOME and its local API is not reachable")
	}
	if err != nil {
		return nil, err
	}
	e, err := openEngine(layout, false)
	if err != nil {
		_ = lock.Unlock()
		return nil, err
	}
	return &local{e: e, lock: lock}, nil
}

func daemon(layout paths.Layout, out io.Writer) error {
	if err := fsx.ProtectDir(layout.State); err != nil {
		return err
	}
	lock, err := fsx.TryLock(layout.LockFile())
	if errors.Is(err, fsx.ErrLocked) {
		if c, err := api.Dial(layout); err == nil && c.Endpoint.PID > 0 {
			_, err := fmt.Fprintf(out, "mm daemon already running for %s (pid %d); attach via api.json\n", layout.Root, c.Endpoint.PID)
			return err
		}
		return errors.New("an mm daemon already runs for this MEGAMIND_HOME")
	}
	if err != nil {
		return err
	}
	defer lock.Unlock()
	logf := func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }
	up := newUpdater(layout, logf)
	if back := up.atStart(); back != "" {
		_ = lock.Unlock()
		return relaunch(up, back)
	}
	e, err := openEngine(layout, true)
	if err != nil {
		return err
	}
	sig, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	// POST /v1/shutdown cancels ctx: the clean stop on Windows, where the
	// App cannot send SIGTERM.
	ctx, stop := context.WithCancel(sig)
	defer stop()
	srv := &api.Server{E: e, Layout: layout, Context: ctx, Stop: stop, Update: func(ctx context.Context) (any, error) { return up.now(ctx) }}
	up.stop = stop
	up.activity = func() update.Activity {
		f := e.InFlight()
		return update.Activity{Deliveries: f.Deliveries, OutboxSending: f.OutboxSending, Commands: f.Commands, Login: f.Login, Requests: srv.Requests()}
	}
	ep, err := srv.Listen()
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "mm daemon %s: root %s, local API %s (token in %s)\n", engine.Version, layout.Root, ep.URL, layout.APIFile())
	served := make(chan error, 1)
	up.run(ctx) // before the engine runs: it sets remote's version hooks
	go func() { served <- srv.Serve() }()
	ran := make(chan struct{})
	go func() { e.Run(ctx); close(ran) }()
	select {
	case <-ctx.Done():
	case err = <-served:
	}
	stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srv.Shutdown(shutdown)
	<-ran
	if next := up.relaunchTarget(); next != "" && err == nil {
		_ = lock.Unlock()
		logf("mm daemon %s: restarting into %s", engine.Version, next)
		return relaunch(up, next)
	}
	return err
}

func login(layout paths.Layout, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	site := fs.String("site", "", "server address (same as the argument)")
	noBrowser := fs.Bool("no-browser", false, "print the URL instead of opening the browser")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case fs.NArg() == 1 && *site == "":
		*site = fs.Arg(0)
	case fs.NArg() > 0:
		return errors.New("use: mm login <server address>")
	}
	if *site = serverAddress(*site); *site == "" {
		*site = strings.TrimRight(os.Getenv("MEGAMIND_DIRECTORY_URL"), "/")
	}
	if c, err := api.Dial(layout); err == nil {
		var started struct {
			AuthorizeURL string `json:"authorize_url"`
		}
		body := map[string]any{"open_browser": !*noBrowser}
		if *site != "" {
			body["site"] = *site
		}
		if err := c.Do(context.Background(), http.MethodPost, "/v1/account/login", body, &started); err != nil {
			return err
		}
		announce(out, started.AuthorizeURL, *noBrowser)
		st, err := waitLogin(func() (engine.StatusView, error) {
			var st engine.StatusView
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err := c.Do(ctx, http.MethodGet, "/v1/status", nil, &st)
			return st, err
		}, 500*time.Millisecond, loginWaitCap)
		if err != nil {
			return err
		}
		if err := printSignedIn(out, st); err != nil {
			return err
		}
		return nil
	}
	l, err := inProcess(layout)
	if err != nil {
		return err
	}
	defer l.close()
	url, done, err := l.e.StartLogin(context.Background(), *site, !*noBrowser)
	if err != nil {
		return err
	}
	announce(out, url, *noBrowser)
	var inc *engine.SyncIncompleteError
	if err := <-done; err != nil && !errors.As(err, &inc) {
		return err
	}
	st := l.e.Status()
	if inc != nil {
		st.Login.Warning = inc.Error()
	}
	if err := printSignedIn(out, st); err != nil {
		return err
	}
	// Without the background mm nothing retries a failed company sync.
	fmt.Fprintln(out, "mm is not running in the background: start it (mm daemon) so companies finish setup and stay in sync.")
	return nil
}

func announce(out io.Writer, url string, noBrowser bool) {
	if noBrowser {
		fmt.Fprintf(out, "Open this URL to sign in:\n%s\n", url)
	} else {
		fmt.Fprintf(out, "Opening the browser to sign in…\nIf it does not open, visit:\n  %s\n\nWaiting for the browser…\n", url)
	}
	if f, ok := out.(*os.File); ok {
		_ = f.Sync()
	}
}

func jsonFlag(name string, args []string) (bool, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return false, err
	}
	if fs.NArg() > 0 {
		return false, fmt.Errorf("%s takes no arguments", name)
	}
	return *asJSON, nil
}

func status(layout paths.Layout, args []string, out io.Writer) error {
	asJSON, err := jsonFlag("status", args)
	if err != nil {
		return err
	}
	var st engine.StatusView
	var sessions *engine.LocalSessionList
	var aliases map[string]any
	daemonUp := false
	if c, err := api.Dial(layout); err == nil {
		if err := c.Do(context.Background(), http.MethodGet, "/v1/status", nil, &st); err != nil {
			return err
		}
		daemonUp = true
		var list engine.LocalSessionList
		if c.Do(context.Background(), http.MethodGet, "/v1/local/sessions", nil, &list) == nil {
			sessions = &list
		}
		_ = c.Do(context.Background(), http.MethodGet, "/v1/mcp/aliases", nil, &aliases)
	} else {
		e, err := openEngine(layout, false)
		if err != nil {
			return err
		}
		st = e.Status()
	}
	account, accountErr := readAccount(layout)
	if asJSON {
		if aliases == nil {
			aliases = mcp.ReadAliasReport(api.AliasFile(layout))
		}
		// Hits per old MCP tool name: an entry with zero hits for 30 days
		// is deleted from mm's alias table (node/internal/mcp/aliases.go).
		v := map[string]any{"daemon": daemonUp, "status": st, "mcp_aliases": aliases}
		if sessions != nil {
			v["sessions"] = sessions
		}
		if accountErr == nil {
			v["account"] = account
		}
		return writeJSON(out, v)
	}
	if accountErr == nil {
		items := listIntegrations(newIntegrationEnv(layout, &account), integrationTable())
		fmt.Fprintln(out, accountLine(account, items))
		fmt.Fprintln(out)
	}
	if err := printStatus(out, st, daemonUp); err != nil || sessions == nil {
		return err
	}
	printSessions(out, *sessions)
	return nil
}

// printSessions lists the local sessions, those in the Desktop apart from
// those outside it (the Desktop's agent list shows only the first), each group
// as a tree: who opened each one and when mm closes it once idle.
func printSessions(out io.Writer, list engine.LocalSessionList) {
	counts := map[string]int{}
	for _, s := range list.Items {
		counts[s.Visibility]++
	}
	if counts[""] > 0 { // a daemon older than this mm: no lineage yet
		fmt.Fprintf(out, "Sessions:   %d (restart the daemon to see who opened them)\n", len(list.Items))
		return
	}
	byID := map[string]engine.LocalSession{}
	for _, s := range list.Items {
		byID[s.ID] = s
	}
	fmt.Fprintf(out, "In the Desktop: %d\n", counts[engine.VisibilityDesk])
	for _, s := range list.Items {
		if s.Visibility == engine.VisibilityDesk {
			printSession(out, s, byID)
		}
	}
	if outside := len(list.Items) - counts[engine.VisibilityDesk]; outside > 0 {
		fmt.Fprintf(out, "Outside the Desktop: %d (%d in background, %d in other terminals or apps)\n",
			outside, counts[engine.VisibilityBackground], counts[engine.VisibilityOther])
	}
	for _, s := range list.Items {
		if s.Visibility != engine.VisibilityDesk {
			printSession(out, s, byID)
		}
	}
	for i, c := range list.Closed {
		if i == 5 {
			break
		}
		fmt.Fprintf(out, "  closed %s %s (%s): %s\n", c.ClosedAt.Local().Format("15:04"), c.Label, c.Reason, strings.Join(c.Resume, " "))
	}
}

// printSession is one line of its group, under its origin when that one is in
// the same group.
func printSession(out io.Writer, s engine.LocalSession, byID map[string]engine.LocalSession) {
	inDesk := s.Visibility == engine.VisibilityDesk
	depth := 0
	for o, ok := byID[s.Origin]; ok && depth < s.Depth && (o.Visibility == engine.VisibilityDesk) == inDesk; o, ok = byID[o.Origin] {
		depth++
	}
	where := map[string]string{engine.VisibilityDesk: "desktop " + s.Terminal, engine.VisibilityBackground: "BACKGROUND", engine.VisibilityOther: "other app"}[s.Visibility]
	by := "you"
	switch s.OpenedBy {
	case "session":
		if o, ok := byID[s.Origin]; ok {
			by = "session " + o.Label
		} else if s.Origin != "" {
			by = "session " + s.Origin + " (closed)"
		} else {
			by = "an agent"
		}
	case "hub":
		by = "hub command"
	}
	line := fmt.Sprintf("  %s%-36s %-8s %-18s opened by %s", strings.Repeat("  ", depth), s.Label, s.Activity, where, by)
	if s.AutoCloseAt != nil {
		line += ", closes " + s.AutoCloseAt.Local().Format("15:04")
	}
	fmt.Fprintln(out, line)
}

func printStatus(out io.Writer, st engine.StatusView, daemonUp bool) error {
	site := st.Site
	if site == "" {
		site = "(not configured)"
	}
	if len(st.Servers) > 1 {
		for i, s := range st.Servers {
			head, note := "", accountLabel(s.Account.Name, s.Account.Email)
			if i == 0 {
				head = "Servers:"
			}
			if s.Site == st.Home {
				note += ", receives your personal sessions"
			}
			fmt.Fprintf(out, "%-11s %s  %s\n", head, s.Site, note)
			if s.Error != "" {
				fmt.Fprintf(out, "%-11s ! %s\n", "", s.Error)
			}
		}
	} else {
		fmt.Fprintf(out, "Site:       %s\n", site)
	}
	if note := homeNote(st); note != "" {
		fmt.Fprintf(out, "Personal:   %s\n", note)
	}
	if st.Account != nil && st.SignedIn {
		fmt.Fprintf(out, "Account:    %s (%s)\n", accountLabel(st.Account.Name, st.Account.Email), st.Account.ID)
	} else {
		fmt.Fprintln(out, "Account:    not signed in")
	}
	fmt.Fprintf(out, "Companies:  %d\n", st.Companies)
	if st.PendingRevocations > 0 {
		fmt.Fprintf(out, "Pending device revocations: %d\n", st.PendingRevocations)
	}
	if daemonUp {
		fmt.Fprintf(out, "Daemon:     running (pid %d), App subscribers: %d\n", st.PID, st.AppSubscribers)
		slugs := make([]string, 0, len(st.Streams))
		for s := range st.Streams {
			slugs = append(slugs, s)
		}
		sort.Strings(slugs)
		for _, s := range slugs {
			label := s
			if s == "lumen" {
				label = "Personal (lumen)"
			}
			fmt.Fprintf(out, "  %-24s %s\n", label, st.Streams[s])
		}
	} else {
		fmt.Fprintln(out, "Daemon:     not running")
	}
	fmt.Fprintf(out, "Root:       %s (vault: %s)\n", st.Root, st.Vault)
	return nil
}

func companies(layout paths.Layout, args []string, out io.Writer) error {
	asJSON, err := jsonFlag("companies", args)
	if err != nil {
		return err
	}
	list, err := listCompanies(layout)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSON(out, list)
	}
	if len(list) == 0 {
		fmt.Fprintln(out, "No companies.")
	}
	for _, c := range list {
		state := "not enrolled"
		if c.Enrolled {
			state = "enrolled"
		}
		at := ""
		if severalServers(list) {
			at = " at " + c.Origin
		}
		fmt.Fprintf(out, "%s  %s  (%s, %s, auto_open=%s)%s\n", c.Slug, c.Name, c.Role, state, c.AutoOpen, at)
		if note := companyNote(c); note != "" {
			fmt.Fprintf(out, "    %s\n", note)
		}
		if c.SyncError != "" {
			fmt.Fprintf(out, "    sync failed: %s\n", c.SyncError)
		}
		if c.BaseFolder != "" {
			fmt.Fprintf(out, "    base folder: %s\n", c.BaseFolder)
		}
		ids := make([]string, 0, len(c.Projects))
		for id := range c.Projects {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			fmt.Fprintf(out, "    %s -> %s\n", id, c.Projects[id])
		}
	}
	return nil
}

func severalServers(list []engine.CompanyView) bool {
	return slices.ContainsFunc(list, func(c engine.CompanyView) bool { return c.Origin != list[0].Origin })
}

// homeNote says that personal sessions are not synced, and how to change it. It
// names no server: a company's is the person's to pick, not mm's to suggest.
func homeNote(st engine.StatusView) string {
	if !st.SignedIn || st.Home != "" {
		return ""
	}
	return "sessions outside company projects stay on this computer (mm home ADDRESS chooses a server for them)"
}

// listCompanies asks the daemon, or syncs in-process when none runs.
func listCompanies(layout paths.Layout) ([]engine.CompanyView, error) {
	var list []engine.CompanyView
	if c, err := api.Dial(layout); err == nil {
		return list, c.Do(context.Background(), http.MethodGet, "/v1/companies", nil, &list)
	}
	l, err := inProcess(layout)
	if err != nil {
		return nil, err
	}
	defer l.close()
	if st := l.e.Status(); st.SignedIn {
		if err := l.e.Sync(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, "mm:", err)
		}
	}
	return l.e.Companies(), nil
}

func mapFolder(layout paths.Layout, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("map", flag.ContinueOnError)
	company := fs.String("company", "", "company slug")
	remove := fs.Bool("remove", false, "remove the project mapping")
	base := fs.Bool("base", false, "set the base folder instead of a project")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var project, folder string
	switch {
	case *base:
		if fs.NArg() != 1 {
			return errors.New("usage: mm map --base FOLDER")
		}
		folder = fs.Arg(0)
	case *remove:
		if fs.NArg() != 1 {
			return errors.New("usage: mm map --remove PROJECT")
		}
		project = fs.Arg(0)
	default:
		if fs.NArg() != 2 {
			return errors.New("usage: mm map [--company SLUG] PROJECT FOLDER")
		}
		project, folder = fs.Arg(0), fs.Arg(1)
	}

	ctx := context.Background()
	slug := *company
	var st engine.StatusView
	var list []engine.CompanyView
	var localEngine *engine.Engine
	c, dialErr := api.Dial(layout)
	if dialErr == nil {
		if err := c.Do(ctx, http.MethodGet, "/v1/status", nil, &st); err != nil {
			return err
		}
		if !slices.Contains(st.Features, engine.AccountBoundCompanyWrites) {
			return errors.New("the running mm daemon does not support account-bound company writes; upgrade and restart it")
		}
	} else {
		l, err := inProcess(layout)
		if err != nil {
			return err
		}
		defer l.close()
		localEngine = l.e
		st = localEngine.Status()
	}
	account := os.Getenv("MEGAMIND_ACCOUNT")
	if account != "" && (!st.SignedIn || st.Account == nil || account != st.Account.ID) {
		return engine.ErrAccountChanged
	}
	if !st.SignedIn || st.Account == nil || st.Account.ID == "" {
		return engine.ErrSignedOut
	}
	account = st.Account.ID
	if slug == "" {
		if c != nil {
			if err := c.Do(ctx, http.MethodGet, "/v1/companies", nil, &list); err != nil {
				return err
			}
		} else {
			if err := localEngine.Sync(ctx); err != nil {
				fmt.Fprintln(os.Stderr, "mm:", err)
			}
			list = localEngine.Companies()
		}
		if len(list) != 1 {
			return errors.New("choose the company with --company SLUG")
		}
		slug = list[0].Slug
	}

	var mapped struct {
		Folder string `json:"folder"`
	}
	if c != nil {
		path := "/v1/companies/" + slug
		switch {
		case *base:
			return c.DoForAccount(ctx, account, http.MethodPut, path+"/prefs", engine.PrefsChange{BaseFolder: &folder}, nil)
		case *remove:
			return c.DoForAccount(ctx, account, http.MethodDelete, path+"/projects/"+project+"/folder", nil, nil)
		default:
			if err := c.DoForAccount(ctx, account, http.MethodPut, path+"/projects/"+project+"/folder", map[string]string{"folder": folder}, &mapped); err != nil {
				return err
			}
		}
	} else {
		if *base {
			_, err := localEngine.SetPrefs(ctx, account, slug, engine.PrefsChange{BaseFolder: &folder})
			return err
		}
		var err error
		mapped.Folder, err = localEngine.MapProject(account, slug, project, folder)
		if err != nil || *remove {
			return err
		}
	}
	fmt.Fprintf(out, "%s/%s -> %s\n", slug, project, mapped.Folder)
	return nil
}

func rotate(layout paths.Layout, args []string, out io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: mm rotate COMPANY")
	}
	if c, err := api.Dial(layout); err == nil {
		if err := c.Do(context.Background(), http.MethodPost, "/v1/companies/"+args[0]+"/rotate", nil, nil); err != nil {
			return err
		}
	} else {
		l, err := inProcess(layout)
		if err != nil {
			return err
		}
		defer l.close()
		if err := l.e.Rotate(context.Background(), args[0]); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "Rotated the %s device bearer.\n", args[0])
	return nil
}

func logout(layout paths.Layout, args []string, out io.Writer) error {
	site, err := oneAddress("logout", args)
	if err != nil {
		return err
	}
	st, err := changeAccount(layout, http.MethodPost, "/v1/account/logout", &site, (*engine.Engine).Logout)
	if err != nil {
		return err
	}
	if st.SignedIn {
		fmt.Fprintf(out, "Left %s. Its companies are gone from this computer; the others stay.\n", site)
	} else {
		fmt.Fprintln(out, "Signed out. Agent company files removed.")
	}
	if note := homeNote(st); note != "" {
		fmt.Fprintf(out, "Personal sessions: %s\n", note)
	}
	if st.PendingRevocations > 0 {
		fmt.Fprintf(out, "%d device revocation(s) pending; mm retries them while it runs.\n", st.PendingRevocations)
	}
	return nil
}

// home shows or chooses the server of the personal sessions.
func home(layout paths.Layout, args []string, out io.Writer) error {
	none := len(args) == 1 && args[0] == "none"
	site, err := oneAddress("home", args)
	if err != nil {
		return err
	}
	var st engine.StatusView
	if site != "" {
		if none {
			site = ""
		}
		st, err = changeAccount(layout, http.MethodPut, "/v1/account/home", &site, (*engine.Engine).SetHome)
	} else {
		var in doctorInput
		in, err = readDoctorInput(layout)
		if st = in.status; err == nil && !st.SignedIn {
			err = engine.ErrSignedOut
		}
	}
	if err != nil {
		return err
	}
	if note := homeNote(st); note != "" {
		_, err = fmt.Fprintln(out, "No server: "+note+".")
		return err
	}
	_, err = fmt.Fprintln(out, st.Home)
	return err
}

func oneAddress(command string, args []string) (string, error) {
	if len(args) > 1 || len(args) == 1 && strings.HasPrefix(args[0], "-") {
		return "", fmt.Errorf("usage: mm %s [server address]", command)
	}
	return serverAddress(strings.Join(args, "")), nil
}

// changeAccount runs a change that takes a server address in the daemon, or
// here when none runs.
func changeAccount(layout paths.Layout, method, path string, site *string, here func(*engine.Engine, context.Context, string) error) (st engine.StatusView, err error) {
	if c, dialErr := api.Dial(layout); dialErr == nil {
		return st, c.Do(context.Background(), method, path, map[string]*string{"site": site}, &st)
	}
	l, err := inProcess(layout)
	if err != nil {
		return st, err
	}
	defer l.close()
	err = here(l.e, context.Background(), *site)
	return l.e.Status(), err
}

func accounts(layout paths.Layout, args []string, out io.Writer) error {
	asJSON, err := jsonFlag("accounts", args)
	if err != nil {
		return err
	}
	var list []engine.AccountView
	if c, err := api.Dial(layout); err == nil {
		if err := c.Do(context.Background(), http.MethodGet, "/v1/accounts", nil, &list); err != nil {
			return err
		}
	} else {
		e, err := openEngine(layout, false)
		if err != nil {
			return err
		}
		list = e.Accounts()
	}
	if asJSON {
		return writeJSON(out, list)
	}
	if len(list) == 0 {
		fmt.Fprintln(out, "No account has signed in on this computer.")
	}
	for _, a := range list {
		mark, state := " ", "signed in"
		if a.Active {
			mark = "*"
		}
		if !a.SignedIn {
			state = "sign-in required"
		}
		if len(a.Servers) > 1 {
			state += fmt.Sprintf(", %d servers", len(a.Servers))
		}
		fmt.Fprintf(out, "%s %s <%s> %s, %d companies, %s\n", mark, a.Name, a.Email, a.ID, a.Companies, state)
	}
	return nil
}

func switchAccount(layout paths.Layout, args []string, out io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: mm switch ACCOUNT")
	}
	if c, err := api.Dial(layout); err == nil {
		if err := c.Do(context.Background(), http.MethodPost, "/v1/account/switch", map[string]string{"account": args[0]}, nil); err != nil {
			return err
		}
	} else {
		l, err := inProcess(layout)
		if err != nil {
			return err
		}
		defer l.close()
		if err := l.e.SwitchAccount(context.Background(), args[0]); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "Active account: %s\n", args[0])
	return nil
}

func stopDaemon(layout paths.Layout, out io.Writer) error {
	c, err := api.Dial(layout)
	if err != nil {
		return err
	}
	if err := c.Do(context.Background(), http.MethodPost, "/v1/shutdown", nil, nil); err != nil {
		return err
	}
	// The daemon holds the root lock until it has stopped.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		lock, err := fsx.TryLock(layout.LockFile())
		if err == nil {
			_ = lock.Unlock()
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the mm daemon (pid %d) did not stop within 10 s", c.Endpoint.PID)
		}
	}
	fmt.Fprintf(out, "Stopped the mm daemon (pid %d).\n", c.Endpoint.PID)
	return nil
}

func writeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false) // read by people and programs, never embedded in HTML
	return enc.Encode(v)
}

// accountLabel renders "Name <email>", or just the e-mail when the account
// has no display name.
func accountLabel(name, email string) string {
	if name = strings.TrimSpace(name); name == "" {
		return email
	}
	return name + " <" + email + ">"
}

// printSignedIn is the short summary shown after mm login.
func printSignedIn(out io.Writer, st engine.StatusView) error {
	who := "Megamind"
	if st.Account != nil {
		who = accountLabel(st.Account.Name, st.Account.Email)
	}
	if i := slices.IndexFunc(st.Servers, func(s engine.ServerView) bool { return s.Site == st.Login.Site }); len(st.Servers) > 1 && i >= 0 {
		s := st.Servers[i]
		fmt.Fprintf(out, "\n✓ Signed in to %s as %s\n", s.Site, accountLabel(s.Account.Name, s.Account.Email))
		fmt.Fprintf(out, "  This account now has %d servers. Not yours? mm logout %s\n", len(st.Servers), s.Site)
	} else {
		fmt.Fprintf(out, "\n✓ Signed in as %s\n", who)
	}
	slugs := make([]string, 0, len(st.Streams))
	for s := range st.Streams {
		slugs = append(slugs, s)
	}
	sort.Strings(slugs)
	switch {
	case len(slugs) > 0:
		fmt.Fprintf(out, "  Companies: %s\n", strings.Join(slugs, ", "))
	case st.Companies > 0:
		fmt.Fprintf(out, "  Companies: %d\n", st.Companies)
	default:
		fmt.Fprintln(out, "  No companies yet: ask an owner for an invite.")
	}
	if note := homeNote(st); note != "" {
		fmt.Fprintf(out, "  Personal: %s\n", note)
	}
	if st.Login.Warning != "" {
		fmt.Fprintf(out, "\n! %s\n  mm retries this sync on its own.\n", st.Login.Warning)
	}
	fmt.Fprintln(out, "\nNext: run mm onboard to match your project folders.")
	return nil
}

// companyNote explains why a company is not connected; empty when there is
// nothing to add.
func companyNote(c engine.CompanyView) string {
	if c.Enrolled || c.SyncError == "" {
		return ""
	}
	return classify(c, true, nil).Message
}

// serverAddress accepts what a person types: megamind.acme.com or
// https://megamind.acme.com/.
func serverAddress(raw string) string {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw != "" && !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	return raw
}

// loginWaitCap is a safety net only: the daemon bounds every sign-in step
// (browser 3 min, exchange 30 s, confirmation 2 min, commit 2 min), so the
// state always leaves "pending" before this.
const loginWaitCap = 15 * time.Minute

// errLoginStillPending is reported instead of a failure when the daemon is
// still finishing: the sign-in may yet succeed.
var errLoginStillPending = errors.New("sign-in is still finishing in mm: run mm status in a moment")

// waitLogin polls the daemon until the sign-in leaves "pending". It never
// reports a failure the daemon did not report.
func waitLogin(poll func() (engine.StatusView, error), every, cap time.Duration) (engine.StatusView, error) {
	deadline := time.Now().Add(cap)
	for {
		time.Sleep(every)
		st, err := poll()
		if err != nil {
			return st, err
		}
		switch st.Login.State {
		case "done":
			return st, nil
		case "failed":
			return st, errors.New(st.Login.Error)
		}
		if time.Now().After(deadline) {
			return st, errLoginStillPending
		}
	}
}
