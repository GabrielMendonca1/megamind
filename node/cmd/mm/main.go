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
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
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
	"megamind/node/internal/workview"
)

const usage = `mm — Megamind client

One account, with the companies of every Megamind server you sign in to
(docs/conta.md). mm alone opens a screen with all of it; ? shows its keys.

Usage:
  mm                                     everything on one screen: what waits for you, who works, the hive;
                                         outside a terminal, one line with the account and the next step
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
  mm usage login PROVIDER NAME --api-key  link a named API key without activating it
  mm quota [--check PROVIDER] [--json]   what is left of each AI account; --check looks at the one in use
  mm usage save PROVIDER NAME            name the current unsaved Agent login
  mm switch ACCOUNT                      make another signed-in account active
  mm logout [ADDRESS]                    leave one server, or all: revoke devices and remove Agent files
  mm home [ADDRESS|none]                 show or choose the server that receives your personal sessions;
                                         without one they stay on this computer
  mm daemon                              run the daemon and the local API
  mm mcp [--harness CLIENT] [--read-only] [--toolsets LIST]  serve MCP over stdio
  mm integrations [--json]               personal agents, Claude Code, Codex, Gemini, Antigravity, Muse, Pi: state
  mm integrations connect|disconnect NAME connect or disconnect one of them
  mm channels [--help]                   connect WhatsApp or Gmail; choose what each project may read
  mm skills [--json]                     skills the companies give to their members' agents
  mm skills publish FOLDER [--company SLUG]   publish or replace one (owners)
  mm skills remove NAME [--company SLUG]
  mm teams [--json]                      the teams of your companies: state and spend
  mm teams stop                          close every team session here and turn all teams off
  mm work [TASK | --network] [--company SLUG] [--json]  the same screen, at who works on what: people, projects, tasks and workers
  mm hive [--company SLUG] [--json]      the same screen, at the hive: its setup, what it does, what it asks you
  mm hive stop | quiet [--off]           stop it, or keep it out of your sessions
  mm hive connect | projects on|off|status  set up this computer
  mm approve [ID] [--no] | setup          say yes to what a worker asks, with your fingerprint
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
	if err := run(os.Args[1:], os.Stdout); errors.Is(err, errNotReady) || errors.Is(err, errWake) {
		os.Exit(2) // the answer was printed: not ready yet, or wake the model
	} else if err != nil {
		fmt.Fprintln(os.Stderr, "mm:", err)
		os.Exit(1)
	}
}

type command func(paths.Layout, []string, io.Writer) error

var commands = map[string]command{
	"usage":        func(_ paths.Layout, args []string, out io.Writer) error { return agentlogin.Run(args, out) },
	"quota":        runQuota,
	"version":      version,
	"daemon":       daemon,
	"mcp":          runMCP,
	"deliver":      runDeliver,
	"skills":       runSkills,
	"channels":     runChannels,
	"teams":        runTeams,
	"work":         runWork,
	"hive":         runHive,
	"approve":      runApprove,
	"setup":        runSetup,
	"integrations": integrations,
	"login":        login,
	"status":       status,
	"companies":    companies,
	"doctor":       runDoctor,
	"sync":         runSync,
	"map":          mapFolder,
	"onboard": func(layout paths.Layout, args []string, out io.Writer) error {
		return onboard(layout, args, os.Stdin, out, os.Stderr)
	},
	"rotate":   rotate,
	"logout":   logout,
	"home":     home,
	"accounts": accounts,
	"switch":   switchAccount,
	"stop":     stopDaemon,
	"update":   runUpdate,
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
		if shown, err := runApp(layout, "", workview.Open{Tab: "Home"}, out); shown {
			return err
		}
		return overview(layout, out)
	}
	if f := commands[args[0]]; f != nil {
		return f(layout, args[1:], out)
	}
	return fmt.Errorf("unknown command %q (mm help)", args[0])
}

func version(_ paths.Layout, _ []string, out io.Writer) error {
	fmt.Fprintln(out, engine.Version)
	return nil
}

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

// node is mm as a command reaches it: the running daemon, or an engine opened
// here while none runs.
type node struct {
	daemon *api.Client
	e      *engine.Engine
	lock   *fsx.Lock
	// account is the one a change is for ("" is whichever is active).
	account string
}

// peek reaches mm to read: here without the lock, so from its last state.
func peek(layout paths.Layout) (*node, error) {
	if c, err := api.Dial(layout); err == nil {
		return &node{daemon: c}, nil
	}
	e, err := openEngine(layout, false)
	return &node{e: e}, err
}

// reach reaches mm to change something.
func reach(layout paths.Layout) (*node, error) {
	if c, err := api.Dial(layout); err == nil {
		return &node{daemon: c}, nil
	}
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
	return &node{e: e, lock: lock}, nil
}

func (n *node) close() {
	if n.lock != nil {
		_ = n.lock.Unlock()
	}
}

// do sends a request to the daemon, or does the same here.
func (n *node) do(ctx context.Context, method, path string, in, out any, here func(*engine.Engine) error) error {
	if n.daemon != nil {
		return n.daemon.DoForAccount(ctx, n.account, method, path, in, out)
	}
	return here(n.e)
}

// read gets one view of mm.
func read[T any](n *node, path string, here func(*engine.Engine) T) (v T, err error) {
	err = n.do(context.Background(), http.MethodGet, path, nil, &v, func(e *engine.Engine) error { v = here(e); return nil })
	return
}

// companies asks the daemon, or syncs here first when none runs.
func (n *node) companies() ([]engine.CompanyView, error) {
	return read(n, "/v1/companies", func(e *engine.Engine) []engine.CompanyView {
		if e.Status().SignedIn {
			if err := e.Sync(context.Background()); err != nil {
				fmt.Fprintln(os.Stderr, "mm:", err)
			}
		}
		return e.Companies()
	})
}

func daemon(layout paths.Layout, _ []string, out io.Writer) error {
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
	return loginUntil(context.Background(), layout, args, out)
}

func loginUntil(ctx context.Context, layout paths.Layout, args []string, out io.Writer) error {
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
	n, err := reach(layout)
	if err != nil {
		return err
	}
	defer n.close()
	if c := n.daemon; c != nil {
		var started struct {
			AuthorizeURL string `json:"authorize_url"`
		}
		body := map[string]any{"open_browser": !*noBrowser}
		if *site != "" {
			body["site"] = *site
		}
		if err := c.Do(ctx, http.MethodPost, "/v1/account/login", body, &started); err != nil {
			return err
		}
		announce(out, started.AuthorizeURL, *noBrowser)
		st, err := waitLogin(ctx, func() (engine.StatusView, error) {
			var st engine.StatusView
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			err := c.Do(ctx, http.MethodGet, "/v1/status", nil, &st)
			return st, err
		}, 500*time.Millisecond, loginWaitCap)
		if err == nil {
			printSignedIn(out, st)
		}
		return err
	}
	url, done, err := n.e.StartLogin(ctx, *site, !*noBrowser)
	if err != nil {
		return err
	}
	announce(out, url, *noBrowser)
	var inc *engine.SyncIncompleteError
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		if err != nil && !errors.As(err, &inc) {
			return err
		}
	}
	st := n.e.Status()
	if inc != nil {
		st.Login.Warning = inc.Error()
	}
	printSignedIn(out, st)
	// Without the background mm nothing retries a failed company sync.
	fmt.Fprintln(out, "mm is not running in the background: start it (mm daemon) so companies finish setup and stay in sync.")
	return nil
}

// loopbackPort is where the browser brings the answer of a sign-in.
func loopbackPort(authorize string) string {
	if u, err := url.Parse(authorize); err == nil {
		if back, err := url.Parse(u.Query().Get("redirect_uri")); err == nil {
			return back.Port()
		}
	}
	return ""
}

var sshName = regexp.MustCompile(`^[\w][\w.-]*$`)

// sudo -i may keep only the original user, not the SSH connection.
func sshTarget() string {
	fields := strings.Fields(os.Getenv("SSH_CONNECTION"))
	user, host, option := os.Getenv("SUDO_USER"), "", ""
	if len(fields) == 4 && net.ParseIP(fields[2]) != nil {
		host = fields[2]
		if n, err := strconv.ParseUint(fields[3], 10, 16); err == nil && n != 22 {
			option = fmt.Sprintf("-p %d ", n)
		}
		if user == "" {
			user = os.Getenv("USER")
		}
	} else if user != "" || os.Getenv("USER") == "megamind-hive" {
		host, _ = os.Hostname()
		if !sshName.MatchString(host) {
			return ""
		}
	} else {
		return ""
	}
	if sshName.MatchString(user) {
		host = user + "@" + host
	}
	return option + host
}

func announce(out io.Writer, url string, noBrowser bool) {
	if noBrowser {
		fmt.Fprintf(out, "Open this URL to sign in:\n%s\n", url)
	} else {
		fmt.Fprintf(out, "Opening the browser to sign in…\nIf it does not open, visit:\n  %s\n\nWaiting for the browser…\n", url)
	}
	tunnel(out, url)
	if f, ok := out.(*os.File); ok {
		_ = f.Sync()
	}
}

func tunnel(out io.Writer, url string) {
	if port := loopbackPort(url); port != "" {
		if target := sshTarget(); target != "" {
			fmt.Fprintf(out, "\nBefore opening the link, run this on the computer with your browser:\n  ssh -N -L %[1]s:127.0.0.1:%[1]s %[2]s\nUse your usual SSH address if it differs. Close the tunnel after signing in.\n", port, target)
		}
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
	n, err := peek(layout)
	if err != nil {
		return err
	}
	st, err := read(n, "/v1/status", (*engine.Engine).Status)
	if err != nil {
		return err
	}
	var sessions *engine.LocalSessionList
	var aliases map[string]any
	if n.daemon != nil {
		var list engine.LocalSessionList
		if n.daemon.Do(context.Background(), http.MethodGet, "/v1/local/sessions", nil, &list) == nil {
			sessions = &list
		}
		_ = n.daemon.Do(context.Background(), http.MethodGet, "/v1/mcp/aliases", nil, &aliases)
	}
	account, accountErr := readAccount(layout)
	if asJSON {
		if aliases == nil {
			aliases = mcp.ReadAliasReport(api.AliasFile(layout))
		}
		// Hits per old MCP tool name: an entry with zero hits for 30 days
		// is deleted from mm's alias table (node/internal/mcp/aliases.go).
		v := map[string]any{"daemon": n.daemon != nil, "status": st, "mcp_aliases": aliases}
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
	printStatus(out, st, n.daemon != nil)
	if sessions != nil {
		printSessions(out, *sessions)
	}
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

func printStatus(out io.Writer, st engine.StatusView, daemonUp bool) {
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
		for _, s := range slices.Sorted(maps.Keys(st.Streams)) {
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
}

func companies(layout paths.Layout, args []string, out io.Writer) error {
	asJSON, err := jsonFlag("companies", args)
	if err != nil {
		return err
	}
	n, err := reach(layout)
	if err != nil {
		return err
	}
	defer n.close()
	list, err := n.companies()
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
		for _, id := range slices.Sorted(maps.Keys(c.Projects)) {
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

	n, err := reach(layout)
	if err != nil {
		return err
	}
	defer n.close()
	st, err := read(n, "/v1/status", (*engine.Engine).Status)
	if err != nil {
		return err
	}
	if n.daemon != nil && !slices.Contains(st.Features, engine.AccountBoundCompanyWrites) {
		return errors.New("the running mm daemon does not support account-bound company writes; upgrade and restart it")
	}
	if account := os.Getenv("MEGAMIND_ACCOUNT"); account != "" && (!st.SignedIn || st.Account == nil || account != st.Account.ID) {
		return engine.ErrAccountChanged
	}
	if !st.SignedIn || st.Account == nil || st.Account.ID == "" {
		return engine.ErrSignedOut
	}
	slug := *company
	if slug == "" {
		list, err := n.companies()
		if err != nil {
			return err
		}
		if len(list) != 1 {
			return errors.New("choose the company with --company SLUG")
		}
		slug = list[0].Slug
	}

	ctx := context.Background()
	n.account = st.Account.ID
	path := "/v1/companies/" + slug
	if *base {
		change := engine.PrefsChange{BaseFolder: &folder}
		return n.do(ctx, http.MethodPut, path+"/prefs", change, nil, func(e *engine.Engine) error {
			_, err := e.SetPrefs(ctx, n.account, slug, change)
			return err
		})
	}
	var mapped struct {
		Folder string `json:"folder"`
	}
	here := func(e *engine.Engine) (err error) {
		mapped.Folder, err = e.MapProject(n.account, slug, project, folder)
		return
	}
	path += "/projects/" + project + "/folder"
	if *remove {
		return n.do(ctx, http.MethodDelete, path, nil, nil, here)
	}
	if err := n.do(ctx, http.MethodPut, path, map[string]string{"folder": folder}, &mapped, here); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s/%s -> %s\n", slug, project, mapped.Folder)
	return nil
}

func rotate(layout paths.Layout, args []string, out io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: mm rotate COMPANY")
	}
	n, err := reach(layout)
	if err != nil {
		return err
	}
	defer n.close()
	ctx := context.Background()
	if err := n.do(ctx, http.MethodPost, "/v1/companies/"+args[0]+"/rotate", nil, nil, func(e *engine.Engine) error { return e.Rotate(ctx, args[0]) }); err != nil {
		return err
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

// changeAccount runs a change that takes a server address.
func changeAccount(layout paths.Layout, method, path string, site *string, here func(*engine.Engine, context.Context, string) error) (st engine.StatusView, err error) {
	n, err := reach(layout)
	if err != nil {
		return st, err
	}
	defer n.close()
	ctx := context.Background()
	err = n.do(ctx, method, path, map[string]*string{"site": site}, &st, func(e *engine.Engine) error {
		err := here(e, ctx, *site)
		st = e.Status()
		return err
	})
	return st, err
}

func accounts(layout paths.Layout, args []string, out io.Writer) error {
	asJSON, err := jsonFlag("accounts", args)
	if err != nil {
		return err
	}
	n, err := peek(layout)
	if err != nil {
		return err
	}
	list, err := read(n, "/v1/accounts", (*engine.Engine).Accounts)
	if err != nil {
		return err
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
	n, err := reach(layout)
	if err != nil {
		return err
	}
	defer n.close()
	ctx := context.Background()
	if err := n.do(ctx, http.MethodPost, "/v1/account/switch", map[string]string{"account": args[0]}, nil, func(e *engine.Engine) error { return e.SwitchAccount(ctx, args[0]) }); err != nil {
		return err
	}
	fmt.Fprintf(out, "Active account: %s\n", args[0])
	return nil
}

func stopDaemon(layout paths.Layout, _ []string, out io.Writer) error {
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
func printSignedIn(out io.Writer, st engine.StatusView) {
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
	slugs := slices.Sorted(maps.Keys(st.Streams))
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

func pauseFor(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// waitLogin polls the daemon until the sign-in leaves "pending". It never
// reports a failure the daemon did not report.
func waitLogin(ctx context.Context, poll func() (engine.StatusView, error), every, cap time.Duration) (engine.StatusView, error) {
	deadline := time.Now().Add(cap)
	for {
		if !pauseFor(ctx, every) {
			return engine.StatusView{}, ctx.Err()
		}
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
