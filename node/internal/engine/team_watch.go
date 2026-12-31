package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"megamind/node/internal/remote"
)

// teamCost sums what a run cost from the session files Pi writes, reading only
// what is new. The box keeps the team's shell away from them.
type teamCost struct {
	usd    float64
	model  string
	offset map[string]int64
}

func (c *teamCost) read(dir string) {
	if c.offset == nil {
		c.offset = map[string]int64{}
	}
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".jsonl") {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		if _, err := f.Seek(c.offset[path], io.SeekStart); err != nil {
			return nil
		}
		in := bufio.NewReader(f)
		for {
			line, err := in.ReadBytes('\n')
			if err != nil {
				return nil // a line still being written is read whole later
			}
			c.offset[path] += int64(len(line))
			if !bytes.Contains(line, []byte(`"usage"`)) {
				continue
			}
			type usage struct{ Cost struct{ Total float64 } }
			var entry struct { // Pi's session-format.md: answers and tools, and apart from them summaries and other calls
				Usage   usage
				Message struct {
					Role     string
					Provider string
					Model    string
					Usage    usage
				}
			}
			if json.Unmarshal(line, &entry) != nil {
				continue
			}
			c.usd += max(entry.Message.Usage.Cost.Total, 0) + max(entry.Usage.Cost.Total, 0)
			if entry.Message.Role == "assistant" && entry.Message.Model != "" {
				c.model = entry.Message.Provider + "/" + entry.Message.Model
			}
		}
	})
}

func (r *teamRun) measure() (float64, string) {
	w := r.watch
	w.costMu.Lock()
	defer w.costMu.Unlock()
	w.cost.read(r.sessionsDir())
	return w.cost.usd, w.cost.model
}

// sweepTeams looks at every run: called every two seconds, one at a time.
func (e *Engine) sweepTeams(ctx context.Context) {
	if !e.teams.sweeping.TryLock() {
		return
	}
	defer e.teams.sweeping.Unlock()
	host, ok := e.opt.Launcher.(teamHost)
	if !ok {
		return
	}
	e.teams.mu.Lock()
	runs := make([]*teamRun, 0, len(e.teams.runs))
	for _, r := range e.teams.runs {
		if !r.starting {
			runs = append(runs, r)
		}
	}
	e.teams.mu.Unlock()
	for _, r := range runs {
		if ctx.Err() != nil {
			return
		}
		if over, _ := e.teamRunOver(r); over == "" {
			e.watchTeamRun(ctx, host, r)
		}
		if over, told := e.teamRunOver(r); over != "" && !told {
			e.settleTeamRun(ctx, host, r)
		}
		if _, told := e.teamRunOver(r); told && !e.opt.Now().Before(r.watch.retry) {
			e.sendTeamRun(ctx, r)
		}
	}
}

// watchTeamRun decides whether a run is over, and why.
func (e *Engine) watchTeamRun(ctx context.Context, host teamHost, r *teamRun) {
	now := e.opt.Now()
	cost, model := r.measure()
	over := ""
	e.mu.Lock()
	active := e.st.Active == r.Account
	e.mu.Unlock()
	e.teams.mu.Lock()
	outcome, said, session := r.Outcome, r.SaidAt, r.Session
	e.teams.mu.Unlock()
	busy, known := false, false
	e.sessions.mu.Lock()
	if s := e.sessions.all[session]; s != nil {
		known, busy = true, s.busy
	}
	e.sessions.mu.Unlock()
	alive := host.Alive(ctx, r.Command)
	if alive {
		r.watch.gone = time.Time{}
	} else if r.watch.gone.IsZero() {
		r.watch.gone = now
	}
	reported := outcome == "done" || outcome == "failed"
	switch {
	case reported && (!alive || !busy || now.Sub(said) > teamLastWords):
		over = endedReported
	case r.Budget > 0 && cost >= r.Budget:
		over = endedLimit
	case now.Sub(r.Started) > teamRunMax:
		over = endedTimeout
	case !active:
		over = endedClosed // its account is not the one in use here any more
	case !alive && now.Sub(r.watch.gone) >= teamGoneGrace:
		over = endedCrashed
	case session == "" && now.Sub(r.Started) > teamHelloLimit:
		over = endedNeverStarted
	case (outcome == "ended" || outcome == "interrupted") && known && !busy && now.Sub(said) > 3*time.Second:
		over = endedTurn
	case outcome == "error" && known && !busy && now.Sub(said) > teamLastWords: // Pi tries again by itself
		over = endedError
	}
	if over != "" {
		e.teams.mu.Lock()
		if r.Over == "" {
			r.Over = over
			e.saveTeamRunsLocked()
		}
		e.teams.mu.Unlock()
		return
	}
	if now.Sub(r.watch.told) < teamProgress {
		return
	}
	r.watch.told = now
	err := e.workingTeamRun(ctx, r, cost, model)
	if teamRunRefused(err) {
		// Stopped, cancelled or given up there. mm ends it and has nothing to say.
		if e.stopTeamRun(ctx, host, r) != nil {
			return // the next look tries again
		}
		e.giveUpTeamRun(r)
	}
}

// teamRunRefused: the server has the run no more, or has its end already.
func teamRunRefused(err error) bool {
	status := remote.HTTPStatus(err)
	return status == http.StatusConflict || status == http.StatusNotFound || errors.Is(err, errTeamElsewhere)
}

// settleTeamRun closes the session, then measures what it leaves.
func (e *Engine) settleTeamRun(ctx context.Context, host teamHost, r *teamRun) {
	if err := e.stopTeamRun(ctx, host, r); err != nil {
		if !r.watch.stuck {
			r.watch.stuck = true
			e.logf("mm: team @%s: its session does not end, mm goes on trying: %v", r.Team, err)
		}
		return
	}
	e.teamGone(ctx, r.Session)
	cost, model := r.measure()
	report := remote.TeamRunReport{State: "ended", EndedBy: r.Over, Text: r.Text, Cost: cost, Model: model, Private: e.teamPrivate(r)}
	if r.Worker {
		report.Seen = &r.Read
	}
	switch r.Over {
	case endedReported:
		report.Status = r.Outcome
	case endedNeverStarted, endedCrashed:
		if report.Text == "" {
			report.Text = e.teamLog(r)
		}
	}
	if report.Private && r.Over != endedReported {
		report.Text = "" // its last words were for nobody, and may quote what it read
	}
	e.teams.mu.Lock()
	if r.repeats(report.Text) != "" { // it read more after its report, or mm started again
		report.Text = resultPrivate
	}
	e.teams.mu.Unlock()
	if r.Kind == "work" && !r.GivenUp {
		if !r.Worker && !report.Private { // a stranger must not write what the hive believes later
			if memory, ok := e.readTeamMemory(r); ok {
				report.Memory = &memory
			}
		}
		if r.Folder != "" && r.Access != "read" {
			commit, err := e.takeTeamCommits(ctx, r)
			if err != nil {
				e.logf("mm: team @%s: its commits stay in %s: %v", r.Team, r.Work, err)
				if report.Status == "done" { // done is not true without them
					report.Status = "failed"
					report.Text = resultText("Megamind could not take the commits of this work out of the team's copy, which stays on its computer.\n\n" + report.Text)
				}
			} else {
				report.Commit, report.Branch, report.Changed = commit, r.branch(), commit != r.Base
			}
			if commit == r.Base && r.Commit == "" {
				// Also what an earlier session committed before it was stopped has the branch.
				if at, err := gitInProject(ctx, r.Folder, "rev-parse", "--verify", "--quiet", "refs/heads/"+r.branch()); err != nil || strings.TrimSpace(string(at)) != commit {
					report.Branch = ""
				}
			}
		}
	}
	e.teams.mu.Lock()
	r.Report = &report
	e.saveTeamRunsLocked()
	e.teams.mu.Unlock()
}

// teamGone takes a closed session off mm's list.
func (e *Engine) teamGone(ctx context.Context, session string) {
	if s, err := e.findSession(ctx, session); err == nil && session != "" {
		e.removeSession(ctx, s)
	}
}

// teamLog is the end of what the Agent printed, for a session that never spoke.
func (e *Engine) teamLog(r *teamRun) string {
	raw, err := os.ReadFile(filepath.Join(e.opt.Layout.Logs(), "agent-"+r.Command+".log"))
	if err != nil {
		return ""
	}
	return resultText(strings.ToValidUTF8(string(raw[max(0, len(raw)-1000):]), ""))
}

var errTeamElsewhere = errors.New("the run came from another enrollment")

// teamLease speaks to the server the run came from, as who it came for.
func (e *Engine) teamLease(ctx context.Context, r *teamRun) (*HubProxy, error) {
	if e.teamElsewhere(r) {
		return nil, errTeamElsewhere
	}
	lease, err := e.OpenHubProxy(ctx, r.Account, r.Company)
	if err != nil {
		return nil, err
	}
	if lease.dev.DeviceID != r.Device || lease.Company.Origin() != r.Origin {
		lease.Close()
		return nil, errTeamElsewhere
	}
	return lease, nil
}

func (e *Engine) tellTeamRun(ctx context.Context, r *teamRun, report remote.TeamRunReport) (remote.TeamRunUpdate, error) {
	lease, err := e.teamLease(ctx, r)
	if err != nil {
		return remote.TeamRunUpdate{}, err
	}
	defer lease.Close()
	return e.hub.TeamRun(lease.ctx, lease.Company, lease.bearer, r.ID, report)
}

// sendTeamRun says the end until the server has it.
func (e *Engine) sendTeamRun(ctx context.Context, r *teamRun) {
	_, err := e.tellTeamRun(ctx, r, *r.Report)
	switch {
	case err == nil || teamRunRefused(err):
		e.dropTeamRun(r)
	case remote.HTTPStatus(err) == http.StatusBadRequest:
		e.logf("mm: team @%s: the server refuses the end of its session: %v", r.Team, err)
		if r.watch.tries++; r.watch.tries < 3 {
			e.teams.mu.Lock()
			r.Report.Text, r.Report.Memory = "[Megamind could not deliver what it said.]", nil
			e.teams.mu.Unlock()
			return
		}
		e.dropTeamRun(r)
	default:
		if r.watch.tries == 0 {
			e.logf("mm: team @%s: its end is not at the server yet, mm goes on trying: %v", r.Team, err)
		}
		r.watch.retry = e.opt.Now().Add(min(2*time.Second<<min(r.watch.tries, 5), time.Minute))
		r.watch.tries++
	}
}
