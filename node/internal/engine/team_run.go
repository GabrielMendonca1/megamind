package engine

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"megamind/node/internal/box"
	"megamind/node/internal/channels"
	"megamind/node/internal/fsx"
	"megamind/node/internal/remote"
)

// The sessions of teams (docs/design/teams.md). The server asks for one run at a
// time per team; mm opens it, watches it from outside, closes it and says what it
// saw. Everything the server hears of a run is measured here: what it cost comes
// from Pi's session file, its commit from Git, its end from the process.
//
// A run is kept on disk until the server has its end. A restart of mm finds the
// Agent alive in its host and goes on watching; it never starts a run again.

// Only a computer with a box offers either kind of run.
const TeamsFeature = "teams_v1"
const WorkersFeature = "workers_v1"
const HiveFeature = "hive_v1"      // docs/design/hive.md
const HiveStateFeature = "hive_v2" // docs/design/mm-app.md

// sessionFeatures are what this computer can do with an open command.
func sessionFeatures() []string {
	features := []string{"inbox_open_v2", OpenProjectFeature, OpenWorktreeFeature, OpenOriginFeature, SessionResultsFeature}
	if _, err := agentExtension("mm.ts"); err == nil && box.Supported() == nil {
		features = append(features, TeamsFeature, WorkersFeature, HiveFeature, HiveStateFeature)
	}
	return features
}

const (
	teamRunMax     = 6 * time.Hour
	teamHelloLimit = 3 * time.Minute
	teamLastWords  = 20 * time.Second // to end the turn after the report
	teamGoneGrace  = 10 * time.Second // the Agent restarts itself on /reload
	teamProgress   = 10 * time.Second
	teamMemoryMax  = 8 << 10
	teamKeep       = 14 * 24 * time.Hour // transcripts and copies, for a person who asks
)

const (
	endedLimit   = "limit"
	endedTimeout = "timeout"
)

// teamRunArgs is team_run of an open command.
type teamRunArgs struct {
	Kind    string  `json:"run"` // work or review
	Team    string  `json:"team"`
	Task    string  `json:"task"`
	Project string  `json:"project"`
	Model   string  `json:"model"`
	Web     bool    `json:"web"`
	Prompt  string  `json:"prompt"`
	Commit  string  `json:"commit"`
	Budget  float64 `json:"budget_usd"`
	Memory  string  `json:"memory"`
	Worker  bool    `json:"worker,omitempty"`
	Access  string  `json:"access,omitempty"`
	Seq     int     `json:"seq,omitempty"`
	Hive    bool    `json:"hive,omitempty"` // it is the hive, or a worker of it
	// What the hive may look at: only the server knows which projects are private.
	Projects []string `json:"projects,omitempty"`
}

var (
	teamNameRule  = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	workerName    = regexp.MustCompile(`^w-[a-z0-9]{15}$`)
	teamModelRule = regexp.MustCompile(`^[A-Za-z0-9][\w.-]{0,63}/[A-Za-z0-9][\w.:/-]{0,127}$`)
	gitCommitRule = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
)

// theHive: it is the session of the hive itself, not of a worker of it.
func (a teamRunArgs) theHive() bool { return a.Hive && !a.Worker }

func (a teamRunArgs) valid() bool {
	if a.Worker {
		if !workerName.MatchString(a.Team) || a.Access != "read" && a.Access != "change" {
			return false
		}
	} else if a.Access != "" {
		return false
	}
	if a.theHive() && (a.Project != "" || a.Kind != "work") {
		return false
	}
	return a.Seq >= 0 && (a.Kind == "work" || a.Kind == "review") && teamNameRule.MatchString(a.Team) && hubItemID.MatchString(a.Task) && teamModelRule.MatchString(a.Model) &&
		(a.Project == "" || remote.ProjectID.MatchString(a.Project)) && a.Prompt != "" && len(a.Prompt) <= 64000 && a.Budget >= 0 && len(a.Memory) <= teamMemoryMax &&
		(a.Commit == "" || gitCommitRule.MatchString(a.Commit))
}

// teamRun is one run on this computer.
type teamRun struct {
	ID      string `json:"id"` // of the server's item
	Command string `json:"command"`
	Account string `json:"account"`
	Company string `json:"company"`
	// The enrollment it came through: a later one, even of the same name, is
	// another company or another person there.
	Device string `json:"device"`
	Origin string `json:"origin"`
	teamRunArgs
	Token   string    `json:"token"` // of its session for mm's API
	Dir     string    `json:"dir"`   // of this run: the Agent's files, none of them in the box
	Work    string    `json:"work"`  // its copy of the project
	Folder  string    `json:"folder,omitempty"`
	Base    string    `json:"base,omitempty"` // the commit it began with
	Started time.Time `json:"started"`
	Session string    `json:"session,omitempty"`
	Opened  bool      `json:"opened,omitempty"` // the session, once: a restart of mm does not undo it

	// A steer may still be queued when the worker writes its report.
	Delivered int                 `json:"delivered,omitempty"`
	Read      int                 `json:"read,omitempty"`
	Unread    []remote.WorkerNews `json:"unread,omitempty"`

	// What the session said, last.
	Outcome string    `json:"outcome,omitempty"` // ended, error, done or failed
	Text    string    `json:"text,omitempty"`
	SaidAt  time.Time `json:"said_at,omitzero"`

	// Over is why mm ended it; from then on only the report is missing.
	Over string `json:"over,omitempty"`
	// GivenUp: the server ended it. Only what it cost still counts there.
	GivenUp bool `json:"given_up,omitempty"`
	// Private: it opened a chat or an email. Never taken back (hive.go).
	Private bool `json:"private,omitempty"`
	// Heard: a chat or an email, whose words must not leave in what it writes.
	Heard  bool `json:"heard,omitempty"`
	heard  *channels.Heard
	Report *remote.TeamRunReport `json:"report,omitempty"`

	starting bool // its host is not there yet: nobody may take that for an end
	watch    *teamWatch
}

// Only sweepTeams and a worker reporting its result measure the cost.
type teamWatch struct {
	costMu sync.Mutex
	cost   teamCost

	// The rest belongs to sweepTeams alone.
	gone  time.Time
	told  time.Time
	tries int
	retry time.Time
	stuck bool // its session does not end, and the log has it
}

type teamStore struct {
	mu       sync.Mutex
	runs     map[string]*teamRun // by command
	endpoint string
	stops    int // of mm teams stop: a launch that began before one does not go on
	sweeping sync.Mutex

	workerDirs sync.Map // folders being prepared or pruned
	fetches    sync.Map // folder -> func() shared by concurrent clones
}

// teamHost is the part of the headless launcher that finds a run by its command,
// also after a restart of mm.
type teamHost interface {
	Launcher
	Alive(ctx context.Context, command string) bool
	StopCommand(ctx context.Context, command string) error
}

// Alive reports whether the host of a command still runs its Agent.
func (h *Headless) Alive(ctx context.Context, command string) bool {
	host, err := h.readHost(command)
	if err != nil {
		return false
	}
	ok, _ := host.call(ctx, agentIdentity{})
	return ok
}

// StopCommand ends the Agent of a command and what it started.
func (h *Headless) StopCommand(ctx context.Context, command string) error {
	host, err := h.readHost(command)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if ok, err := host.call(ctx, host.Agent); !ok {
		if err == nil {
			err = ErrNotLaunched
		}
		return err
	}
	return nil
}

// stopTeamRun ends the Agent of r and what its shell left in the background,
// each in a process group of its own (team_shell.ts).
func (e *Engine) stopTeamRun(ctx context.Context, host teamHost, r *teamRun) error {
	if err := host.StopCommand(ctx, r.Command); err != nil && host.Alive(ctx, r.Command) {
		return err
	}
	raw, _ := os.ReadFile(filepath.Join(r.Dir, "groups"))
	for line := range strings.Lines(string(raw)) {
		var group int
		var began int64
		if n, _ := fmt.Sscan(line, &group, &began); n == 2 && group > 1 {
			killGroup(ctx, group, time.UnixMilli(began))
		}
	}
	return nil
}

// teamsDir is without links, as the folders of sessions are.
func (e *Engine) teamsDir() string {
	state := e.opt.Layout.State
	if real, err := filepath.EvalSymlinks(state); err == nil {
		state = real
	}
	return filepath.Join(state, "teams")
}
func (e *Engine) teamRunsPath() string { return filepath.Join(e.opt.Layout.State, "team-runs.json") }

// own is where the home of the team is. A reviewer has another: what the work
// left in the team's home could change what the check shows. So has every session
// of the hive: a stranger's words in one must not be what a later one believes.
func (r *teamRun) own() string {
	if r.Kind == "review" || r.theHive() {
		return filepath.Join(r.Dir, "own")
	}
	// One for each project: what a private one leaves here is not for the next.
	return filepath.Join(r.teamDir(), "own-"+teamDirKey(r.Project))
}

// teamDirKey tells names apart that a disk or a person may not: Web and web, or
// the companies of one name on two servers.
func teamDirKey(names ...string) string {
	raw, _ := json.Marshal(names)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:6])
}
func (r *teamRun) teamDir() string     { return filepath.Dir(filepath.Dir(r.Dir)) }
func (r *teamRun) home() string        { return filepath.Join(r.own(), "home") }
func (r *teamRun) tmp() string         { return filepath.Join(r.own(), "tmp") }
func (r *teamRun) agentRoot() string   { return filepath.Join(r.Dir, "megamind") }
func (r *teamRun) sessionsDir() string { return filepath.Join(r.Dir, "sessions") }
func (r *teamRun) branch() string      { return "team/" + r.Team + "/" + r.Task }
func (r *teamRun) sameTeam(o *teamRun) bool {
	return r.Account == o.Account && r.Company == o.Company && r.Team == o.Team && r.Worker == o.Worker
}

// loadTeamRuns runs once, before any session registers.
func (e *Engine) loadTeamRuns() {
	e.teams.runs = map[string]*teamRun{}
	raw, err := os.ReadFile(e.teamRunsPath())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var list []*teamRun
	if err == nil {
		err = json.Unmarshal(raw, &list)
	}
	if err != nil {
		e.logf("mm: team runs: %v", err)
		return
	}
	for _, r := range list {
		if r != nil && validCommandID(r.Command) {
			r.watch = &teamWatch{}
			e.teams.runs[r.Command] = r
		}
	}
}

func (e *Engine) saveTeamRunsLocked() {
	list := make([]*teamRun, 0, len(e.teams.runs))
	for _, r := range e.teams.runs {
		list = append(list, r)
	}
	raw, err := json.Marshal(list)
	if err == nil {
		err = fsx.WriteFile(e.teamRunsPath(), raw)
	}
	if err != nil {
		e.logf("mm: team runs: %v", err)
	}
}

// TeamEndpoint gives the live runs mm's new address: each one's Agent reads it
// from its own api.json, with a token that reaches only its own session.
func (e *Engine) TeamEndpoint(url string) {
	e.teams.mu.Lock()
	defer e.teams.mu.Unlock()
	e.teams.endpoint = url
	for _, r := range e.teams.runs {
		if r.Over == "" {
			if err := e.writeTeamEndpointLocked(r); err != nil {
				e.logf("mm: team @%s: %v", r.Team, err)
			}
		}
	}
}

func (e *Engine) writeTeamEndpointLocked(r *teamRun) error {
	raw, _ := json.Marshal(map[string]any{"url": e.teams.endpoint, "token": r.Token, "pid": os.Getpid(), "version": Version})
	return fsx.WriteFile(filepath.Join(r.agentRoot(), "mm", "api.json"), raw)
}

// openTeam does the open commands of teams: a session, or an act a person
// approved. ok is false for any other command.
func (rs *runners) openTeam(ctx context.Context, r *runner, cmd remote.Command) (remote.Result, bool) {
	var args struct {
		Run *teamRunArgs `json:"team_run"`
		Act *TeamAct     `json:"team_act"`
	}
	if cmd.Kind != "open" || json.Unmarshal(cmd.Args, &args) != nil || args.Run == nil && args.Act == nil {
		return remote.Result{}, false
	}
	if args.Run != nil {
		return rs.openTeamRun(ctx, r, cmd, *args.Run), true
	}
	if code := rs.e.startTeamAct(r.account, r.slug, r.device, *args.Act); code != "" {
		return fail(code), true
	}
	return remote.Result{OK: true}, true
}

// openTeamRun does an open command with team_run.
func (rs *runners) openTeamRun(ctx context.Context, r *runner, cmd remote.Command, args teamRunArgs) remote.Result {
	e := rs.e
	host, ok := e.opt.Launcher.(teamHost)
	if !ok || !args.valid() || !hubItemID.MatchString(cmd.Task) || !validCommandID(cmd.ID) {
		return fail("invalid_request")
	}
	if err := box.Supported(); err != nil {
		e.logf("mm: team @%s: this computer has no box for its shell: %v", args.Team, err)
		return fail("no_sandbox_on_this_computer")
	}
	args.Web = args.Web && !args.theHive() // it reads chats, and nothing of them may leave with a request
	run := &teamRun{ID: cmd.Task, Command: cmd.ID, Account: r.account, Company: r.slug, teamRunArgs: args, Token: "team_" + randomHex(32), Started: e.opt.Now(), starting: true, watch: &teamWatch{}}
	e.mu.Lock()
	b, err := e.bindingLocked(r.account, r.slug)
	person := ""
	if err == nil {
		run.Device, run.Origin, person = b.dev.DeviceID, b.dev.Company.Origin(), b.dev.User
	}
	e.mu.Unlock()
	if err != nil || run.Device != r.device { // the command came to an earlier enrollment
		return fail("company_unavailable")
	}
	parent := filepath.Join(e.teamsDir(), r.slug+"-"+teamDirKey(r.account, run.Origin, person))
	if run.Worker {
		parent = filepath.Join(parent, ".workers") // never prune a regular team with a similar name
		dir := filepath.Join(parent, run.Team)
		if _, busy := e.teams.workerDirs.LoadOrStore(dir, true); busy {
			return fail("already_started")
		}
		defer e.teams.workerDirs.Delete(dir)
		run.Delivered, run.Read = args.Seq, args.Seq
	}
	run.Dir = filepath.Join(parent, args.Team, "runs", cmd.ID)
	run.Prompt = "" // it is in the session's file
	e.teams.mu.Lock()
	if e.teams.runs[cmd.ID] != nil {
		e.teams.mu.Unlock()
		return fail("already_started")
	}
	stops := e.teams.stops
	var old []*teamRun
	for _, o := range e.teams.runs {
		if o.sameTeam(run) {
			old = append(old, o)
		}
	}
	e.teams.mu.Unlock()
	// The server gives a team one run at a time. One that is still here is one it
	// gave up: it ends before the next begins, so nothing runs twice.
	for _, o := range old {
		if err := e.stopTeamRun(ctx, host, o); err != nil {
			e.logf("mm: team @%s: its last session does not end: %v", args.Team, err)
			return fail("last_session_still_runs")
		}
		e.giveUpTeamRun(o) // and sweepTeams says what it cost
	}
	if run.Worker {
		e.pruneWorkers(parent)
	}
	if code := e.prepareTeamRun(ctx, run, args.Prompt); code != "" {
		return fail(code)
	}
	prompt := args.Prompt
	if run.Kind == "work" && !run.Worker {
		prompt = "<memory>\n" + cmp.Or(strings.TrimSpace(run.Memory), "Empty: this is your first task.") + "\n</memory>\n\n" + prompt
	}
	launch, err := e.teamLaunch(run, prompt)
	if err != nil {
		e.logf("mm: team @%s: %v", args.Team, err)
		return fail("agent_not_installed")
	}
	e.teams.mu.Lock()
	if e.teams.stops != stops {
		e.teams.mu.Unlock()
		return fail("teams_stopped")
	}
	e.teams.runs[run.Command] = run
	err = e.writeTeamEndpointLocked(run)
	e.saveTeamRunsLocked()
	e.teams.mu.Unlock()
	if err == nil {
		_, err = host.Start(launch)
	}
	e.teams.mu.Lock()
	run.starting = false
	if err == nil && e.teams.stops != stops { // stopped before there was a process to stop
		err = errors.New("the teams were stopped")
	}
	e.teams.mu.Unlock()
	if err != nil {
		e.logf("mm: team @%s: %v", args.Team, err)
		_ = e.stopTeamRun(context.WithoutCancel(ctx), host, run)
		e.dropTeamRun(run)
		return fail("execution_failed")
	}
	return remote.Result{OK: true, Terminal: "team:" + args.Team}
}

// teamRunOver is how r ended, "" while it runs, and whether its report is made.
func (e *Engine) teamRunOver(r *teamRun) (string, bool) {
	e.teams.mu.Lock()
	defer e.teams.mu.Unlock()
	return r.Over, r.Report != nil
}

// giveUpTeamRun ends a run the server ended already.
func (e *Engine) giveUpTeamRun(r *teamRun) {
	e.teams.mu.Lock()
	defer e.teams.mu.Unlock()
	if r.Over == "" {
		r.Over, r.GivenUp = endedClosed, true
		e.saveTeamRunsLocked()
	}
}

func (e *Engine) dropTeamRun(r *teamRun) {
	e.teams.mu.Lock()
	defer e.teams.mu.Unlock()
	if r.Worker {
		now := e.opt.Now()
		_ = os.Chtimes(r.teamDir(), now, now)
	}
	delete(e.teams.runs, r.Command)
	e.saveTeamRunsLocked()
	_ = os.RemoveAll(r.agentRoot())
	if r.Kind == "review" {
		_ = os.RemoveAll(r.Work)
	}
}

// TeamSession is who holds a team token.
type TeamSession struct {
	Run, Command, Company, Session, Kind, Team, Work, Access string
	Opened, Worker, Hive                                     bool
}

// TeamByToken finds the live run of a token, for the local API.
func (e *Engine) TeamByToken(token string) (TeamSession, bool) {
	if !strings.HasPrefix(token, "team_") {
		return TeamSession{}, false
	}
	var run *teamRun
	var out TeamSession
	e.teams.mu.Lock()
	for _, r := range e.teams.runs {
		if sameSecret(r.Token, token) && r.Over == "" {
			run, out = r, TeamSession{Run: r.ID, Command: r.Command, Company: r.Company, Session: r.Session, Kind: r.Kind, Team: r.Team, Work: r.Work, Opened: r.Opened, Worker: r.Worker, Access: r.Access, Hive: r.Hive}
		}
	}
	e.teams.mu.Unlock()
	if run == nil || e.teamElsewhere(run) {
		return TeamSession{}, false
	}
	return out, true
}

// teamElsewhere: the enrollment the run came through is gone for good. A server
// that is only signed out or away keeps its runs.
func (e *Engine) teamElsewhere(r *teamRun) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.st.Accounts[r.Account]
	if a == nil {
		return true
	}
	dev := a.Devices[r.Company]
	return dev == nil || dev.Retired || dev.DeviceID != r.Device || dev.Company.Origin() != r.Origin
}

// ErrTeamSession: what a run may not open.
var ErrTeamSession = errors.New("not the session of this run")

// OpenTeamSession opens the session of a run. Where it works and who speaks for
// it are the run's, never its own word: a session in another folder would be
// one of the person's.
func (e *Engine) OpenTeamSession(ctx context.Context, team TeamSession, in SessionOpen) (SessionOpened, error) {
	in.ID = strings.ToLower(in.ID)
	if in.Command != team.Command || in.Origin != "" || team.Session != "" && team.Session != in.ID {
		return SessionOpened{}, ErrTeamSession
	}
	mm := "mm"
	in.Cwd, in.HubPresence, in.Space, in.Terminal = team.Work, &mm, "", ""
	// First, so that whatever the server sends finds the run's session.
	if !e.TeamOpened(team.Command, in.ID) {
		return SessionOpened{}, ErrTeamSession
	}
	out, err := e.OpenSession(ctx, in)
	out.Context.Static = ContextText{} // it names the person's other companies and folders
	if err == nil && !team.Opened {
		e.teams.mu.Lock()
		if r := e.teams.runs[team.Command]; r != nil {
			r.Opened = true
			e.saveTeamRunsLocked()
		}
		e.teams.mu.Unlock()
	}
	return out, err
}

// TeamOpened ties the run to the session its Agent opened: one, and never one
// that was here before for something else.
func (e *Engine) TeamOpened(command, session string) bool {
	e.sessions.mu.Lock()
	other := e.sessions.all[session]
	e.sessions.mu.Unlock()
	if other != nil && other.in.Command != command {
		return false
	}
	e.teams.mu.Lock()
	defer e.teams.mu.Unlock()
	r := e.teams.runs[command]
	if r == nil || r.Session != "" && r.Session != session {
		return false
	}
	if r.Session != session {
		r.Session = session
		e.saveTeamRunsLocked()
	}
	return true
}

// teamFolder is the company and project of a team's copy: no person mapped it.
func (e *Engine) teamFolder(account, cwd string) (company, project string, ok bool) {
	if !within(cwd, e.teamsDir()) {
		return "", "", false
	}
	e.teams.mu.Lock()
	defer e.teams.mu.Unlock()
	for _, r := range e.teams.runs {
		if r.Account == account && r.Over == "" && within(cwd, r.Work) {
			return r.Company, r.Project, true
		}
	}
	return "", "", true // a folder of teams, but of no live one: nobody's
}

// TeamTurn is what the Agent's client says when its turn ends or fails.
func (e *Engine) TeamTurn(command string, in SessionResult) {
	e.teamSaid(command, in.Outcome, in.Text)
}

func (e *Engine) teamSaid(command, outcome, text string) {
	e.teams.mu.Lock()
	defer e.teams.mu.Unlock()
	r := e.teams.runs[command]
	if r == nil || r.Over != "" || r.Outcome == "done" || r.Outcome == "failed" {
		return // the report is the last word
	}
	e.teamSaidLocked(r, outcome, text)
}

func (e *Engine) teamSaidLocked(r *teamRun, outcome, text string) {
	r.Outcome, r.Text, r.SaidAt = outcome, resultText(text), e.opt.Now()
	e.saveTeamRunsLocked()
}

// TeamError is a refusal the session can act on.
type TeamError struct{ Code, Message string }

func (e *TeamError) Error() string { return e.Message }

var teamReportParts = []string{"What changed:", "Proof:", "Needs:"}

// TeamReport is reply_request of a team's session on its own run. mm checks what
// can be checked while the session can still correct it.
func (e *Engine) TeamReport(ctx context.Context, command, status, text string) error {
	if status != "done" && status != "failed" {
		return &TeamError{"invalid_request", "Report with status done or failed. Nothing else is needed while you work."}
	}
	r := e.teamRunCopy(command)
	if r == nil {
		return &TeamError{"conflict", "This session has no task any more."}
	}
	if strings.TrimSpace(text) == "" || len(text) > 6<<10 {
		return &TeamError{"invalid_request", "Add a result of at most 6 KB."}
	}
	if localSecret(text) {
		return &TeamError{"secret_detected", "The result contains a credential. Take it out."}
	}
	if r.Kind == "work" {
		at := 0
		for _, part := range teamReportParts {
			i := strings.Index(strings.ToLower(text[at:]), strings.ToLower(part))
			if i < 0 {
				return &TeamError{"invalid_request", `The result has three parts, in this order, each starting with its name: "What changed:", "Proof:", "Needs:". Write them for somebody who did not follow the work.`}
			}
			at += i + len(part)
		}
		if status == "done" && r.Folder != "" && r.Access != "read" {
			if left, err := e.teamGit(ctx, r, "status", "--porcelain", "--untracked-files=normal"); err != nil || strings.TrimSpace(left) != "" {
				return &TeamError{"uncommitted_changes", "Your copy has changes that are not committed, and only commits leave it. Commit them, or remove what is not part of the work:\n" + oneLine(left, 600)}
			}
		}
	}
	if r.Worker {
		return e.workerReport(ctx, r, status, text)
	}
	e.teamSaid(command, status, text)
	return nil
}

// teamHolds reports whether a session is the one of a team's run.
func (e *Engine) teamHolds(session string) bool {
	e.teams.mu.Lock()
	defer e.teams.mu.Unlock()
	for _, r := range e.teams.runs {
		if r.Session == session {
			return true
		}
	}
	return false
}

func (e *Engine) teamRunCopy(command string) *teamRun {
	e.teams.mu.Lock()
	defer e.teams.mu.Unlock()
	r := e.teams.runs[command]
	if r == nil || r.Over != "" {
		return nil
	}
	c := *r
	return &c
}

// TeamsStop ends every team session of this computer at once, then turns the
// teams off on every server. The first part needs no network.
func (e *Engine) TeamsStop(ctx context.Context) (sessions int, failed map[string]string) {
	host, _ := e.opt.Launcher.(teamHost)
	e.teams.mu.Lock()
	e.teams.stops++
	runs := []*teamRun{}
	for _, r := range e.teams.runs {
		if r.Over == "" {
			runs = append(runs, r)
		}
	}
	e.teams.mu.Unlock()
	failed = map[string]string{}
	for _, r := range runs {
		if host == nil {
			continue
		}
		if err := e.stopTeamRun(ctx, host, r); err != nil {
			failed["@"+r.Team] = err.Error()
			continue
		}
		sessions++
	}
	e.mu.Lock()
	account := e.st.Active
	e.mu.Unlock()
	for _, c := range e.Companies() {
		if !c.Enrolled {
			continue
		}
		lease, err := e.OpenHubProxy(ctx, account, c.Slug)
		if err == nil {
			err = e.hub.TeamsStop(lease.ctx, lease.Company, lease.bearer)
			lease.Close()
		}
		if status := remote.HTTPStatus(err); err != nil && status != http.StatusNotFound {
			failed[c.Slug] = err.Error()
		}
	}
	return sessions, failed
}

// Teams lists the teams of every company of the account.
func (e *Engine) Teams(ctx context.Context) (map[string][]remote.Team, map[string]string) {
	e.mu.Lock()
	account := e.st.Active
	e.mu.Unlock()
	out, failed := map[string][]remote.Team{}, map[string]string{}
	for _, c := range e.Companies() {
		if !c.Enrolled {
			continue
		}
		lease, err := e.OpenHubProxy(ctx, account, c.Slug)
		if err == nil {
			out[c.Slug], err = e.hub.Teams(lease.ctx, lease.Company, lease.bearer)
			lease.Close()
		}
		if err != nil {
			delete(out, c.Slug)
			if remote.HTTPStatus(err) != http.StatusNotFound {
				failed[c.Slug] = err.Error()
			}
		}
	}
	return out, failed
}
