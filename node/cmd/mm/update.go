package main

// mm updates itself (docs/mm-releases.md, "Self-update"). The daemon checks
// the site soon after it starts and then about hourly; a Megamind-Min-Mm
// answer from the site or a hub above this version makes it check at once.
// A newer signed release is downloaded next to the binary, verified, started
// once ("version"), swapped in atomically, and the daemon restarts into it
// when nothing is in flight. The new version is on probation: if it does not
// pass its health check, or does not survive MaxStarts starts, the previous
// binary comes back and that version is never installed again.
//
// MEGAMIND_AUTO_UPDATE=0 turns the automatic checks off; mm update and
// mm update --check still work.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/fsx"
	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
	"megamind/node/internal/update"
)

// UpdateResult is POST /v1/update and the output of mm update.
type UpdateResult struct {
	// State: up_to_date, installed (restarts when idle), skipped (a version
	// that failed before), disabled.
	State   string `json:"state"`
	Current string `json:"current"`
	Latest  string `json:"latest,omitempty"`
	Waiting string `json:"waiting,omitempty"`
	Message string `json:"message,omitempty"`
}

func markerPath(layout paths.Layout) string { return filepath.Join(layout.State, "update.json") }
func updateLock(layout paths.Layout) string { return filepath.Join(layout.State, "update.lock") }

// install checks, downloads, verifies and swaps in a newer release. It
// returns the installed release, or ok=false with the reason in res.
func install(ctx context.Context, cfg update.Config, layout paths.Layout, exe string) (UpdateResult, bool, error) {
	res := UpdateResult{Current: engine.Version}
	lock, err := fsx.TryLock(updateLock(layout))
	if err != nil {
		return res, false, errors.New("another mm update is running")
	}
	defer lock.Unlock()
	if cfg.Source.HTTP == nil {
		cfg.Source.HTTP = remote.NewHTTPClient()
	}
	r, err := cfg.Source.Check(ctx, engine.Version)
	if errors.Is(err, update.ErrUpToDate) {
		res.State = "up_to_date"
		return res, false, nil
	}
	if err != nil {
		return res, false, err
	}
	res.Latest = r.Version
	m := update.ReadMarker(markerPath(layout))
	if m.Bad == r.Version {
		res.State, res.Message = "skipped", r.Version+" failed its health check here before; waiting for a newer release"
		return res, false, nil
	}
	if m.Pending() && m.To == r.Version {
		res.State = "installed"
		return res, true, nil // already swapped in, waiting to restart
	}
	staged, err := cfg.Source.Download(ctx, r, filepath.Dir(exe))
	if err != nil {
		return res, false, err
	}
	if err := update.Preflight(ctx, staged, r.Version); err != nil {
		os.Remove(staged)
		return res, false, err
	}
	prev, err := update.Swap(exe, staged, update.IsWindows)
	if err != nil {
		os.Remove(staged)
		return res, false, err
	}
	m = update.Marker{From: engine.Version, To: r.Version, Exe: exe, Previous: prev, At: time.Now().UTC(), Bad: m.Bad}
	if err := update.WriteMarker(markerPath(layout), m); err != nil {
		// Without the marker there is no probation: put the old binary back.
		if rerr := update.Restore(exe, prev, update.IsWindows); rerr != nil {
			return res, false, fmt.Errorf("%w (and restoring the previous mm: %v)", err, rerr)
		}
		return res, false, err
	}
	res.State = "installed"
	return res, true, nil
}

// updater is the daemon's side.
type updater struct {
	cfg    update.Config
	ok     bool   // this build updates itself
	exe    string // the binary to update, "" if it may not
	why    string // why exe is ""
	auto   bool
	layout paths.Layout
	logf   func(string, ...any)

	activity func() update.Activity
	stop     func() // ends the daemon; daemon() then relaunches next

	mu        sync.Mutex
	next      string // binary to relaunch into after the stop
	restartOn bool   // a restart is already scheduled
	kick      chan struct{}
	kicked    time.Time
	probation update.Marker
}

func newUpdater(layout paths.Layout, logf func(string, ...any)) *updater {
	u := &updater{layout: layout, logf: logf, kick: make(chan struct{}, 1), auto: os.Getenv("MEGAMIND_AUTO_UPDATE") != "0"}
	u.cfg, u.ok = update.Configured(engine.ReleaseChannel)
	if !u.ok {
		u.why = "this build does not update itself (development build)"
		return u
	}
	u.cfg.Source.HTTP = remote.NewHTTPClient()
	exe, err := u.cfg.Executable()
	if err != nil {
		u.why = err.Error()
		return u
	}
	u.exe = exe
	return u
}

// atStart runs before the engine opens. It returns a binary to relaunch into
// at once when this version failed its probation too many times.
func (u *updater) atStart() string {
	path := markerPath(u.layout)
	m := update.ReadMarker(path)
	next, rollback := update.Probation(m, engine.Version)
	if next != m {
		if err := update.WriteMarker(path, next); err != nil {
			u.logf("mm: update: %v", err)
		}
	}
	if rollback {
		if err := update.Restore(m.Exe, m.Previous, update.IsWindows); err != nil {
			u.logf("mm: update: %s did not start after %d tries and the previous mm could not come back: %v", m.To, update.MaxStarts, err)
			return ""
		}
		u.logf("mm: update: %s did not start after %d tries; back to %s", m.To, update.MaxStarts, m.From)
		return m.Exe
	}
	u.probation = next
	if u.exe != "" {
		if lock, err := fsx.TryLock(updateLock(u.layout)); err == nil {
			update.Cleanup(u.exe)
			_ = lock.Unlock()
		}
	}
	return ""
}

// run starts the probation check and, unless turned off, the schedule.
func (u *updater) run(ctx context.Context) {
	if u.probation.Pending() {
		go u.probe(ctx)
	}
	remote.ClientVersion = engine.Version
	if !u.auto || u.exe == "" {
		if u.ok && u.exe == "" {
			u.logf("mm: update: %s", u.why)
		}
		return
	}
	remote.MinVersion = u.minVersion
	go u.loop(ctx)
}

// probe is the health check of a just-installed version: the local API
// answers with this version after the probation time.
func (u *updater) probe(ctx context.Context) {
	m := u.probation
	select {
	case <-ctx.Done():
		return
	case <-time.After(u.cfg.Timing.Probation):
	}
	err := u.health(ctx)
	if ctx.Err() != nil {
		return
	}
	path := markerPath(u.layout)
	if err == nil {
		if werr := update.WriteMarker(path, update.Marker{Bad: m.Bad}); werr != nil {
			u.logf("mm: update: %v", werr)
		}
		u.logf("mm: update: now on %s (from %s)", engine.Version, m.From)
		return
	}
	u.logf("mm: update: %s failed its health check (%v); back to %s", m.To, err, m.From)
	if rerr := update.Restore(m.Exe, m.Previous, update.IsWindows); rerr != nil {
		u.logf("mm: update: the previous mm could not come back: %v", rerr)
		return
	}
	_ = update.WriteMarker(path, update.Marker{Bad: m.To})
	u.restartInto(m.Exe)
}

func (u *updater) health(ctx context.Context) error {
	if u.cfg.Unhealthy != "" && u.cfg.Unhealthy == engine.Version {
		return errors.New("test build marked unhealthy")
	}
	c, err := api.Dial(u.layout)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var st engine.StatusView
	if err := c.Do(ctx, http.MethodGet, "/v1/status", nil, &st); err != nil {
		return err
	}
	if st.Version != engine.Version || st.PID != os.Getpid() {
		return fmt.Errorf("local API answers version %s pid %d", st.Version, st.PID)
	}
	return nil
}

func (u *updater) jitter(d time.Duration) time.Duration {
	if j := u.cfg.Timing.Jitter; j > 0 {
		d += time.Duration(rand.Int64N(int64(2*j))) - j
	}
	return max(d, time.Second)
}

func (u *updater) loop(ctx context.Context) {
	wait := u.jitter(u.cfg.Timing.First)
	for {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-u.kick:
			timer.Stop()
		case <-timer.C:
		}
		res, err := u.now(ctx)
		if err != nil && ctx.Err() == nil {
			u.logf("mm: update: %v", err)
		} else if res.State == "installed" {
			return // restarting
		}
		wait = u.jitter(u.cfg.Timing.Every)
	}
}

// minVersion is a Megamind-Min-Mm answer: check now if this mm is older,
// at most once per check interval (the site may not have it yet).
func (u *updater) minVersion(need string) {
	if !update.Newer(need, engine.Version) {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	every := min(u.cfg.Timing.Every, 10*time.Minute)
	if time.Since(u.kicked) < every {
		return
	}
	u.kicked = time.Now()
	u.logf("mm: update: the site or a hub needs mm %s or newer; checking now", need)
	select {
	case u.kick <- struct{}{}:
	default:
	}
}

// now is one check and install; on success the daemon restarts once idle.
// POST /v1/update (mm update) calls it too.
func (u *updater) now(ctx context.Context) (UpdateResult, error) {
	if u.exe == "" {
		return UpdateResult{State: "disabled", Current: engine.Version, Message: u.why}, nil
	}
	res, installed, err := install(ctx, u.cfg, u.layout, u.exe)
	if err != nil || !installed {
		return res, err
	}
	if ok, why := update.SafeToRestart(u.activity()); !ok {
		res.Waiting = why
	}
	u.logf("mm: update: installed %s; restarting when idle", res.Latest)
	u.restartWhenIdle()
	return res, nil
}

func (u *updater) restartWhenIdle() {
	u.mu.Lock()
	if u.restartOn {
		u.mu.Unlock()
		return
	}
	u.restartOn = true
	u.mu.Unlock()
	go func() {
		said := ""
		for {
			ok, why := update.SafeToRestart(u.activity())
			if ok {
				u.restartInto(u.exe)
				return
			}
			if why != said {
				u.logf("mm: update: restart waits: %s", why)
				said = why
			}
			time.Sleep(time.Second)
		}
	}()
}

func (u *updater) restartInto(exe string) {
	u.mu.Lock()
	u.next = exe
	u.mu.Unlock()
	u.stop()
}

// relaunchTarget is the binary to start after the daemon stopped, or "".
func (u *updater) relaunchTarget() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.next
}

// runUpdate is mm update [--check].
func runUpdate(layout paths.Layout, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	check := fs.Bool("check", false, "only report whether a newer mm exists")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: mm update [--check]")
	}
	cfg, ok := update.Configured(engine.ReleaseChannel)
	if !ok {
		return fmt.Errorf("mm %s does not update itself (development build); install a release from the site", engine.Version)
	}
	cfg.Source.HTTP = remote.NewHTTPClient()
	ctx := context.Background()
	if *check {
		r, err := cfg.Source.Check(ctx, engine.Version)
		if errors.Is(err, update.ErrUpToDate) {
			_, err = fmt.Fprintf(out, "mm %s is up to date.\n", engine.Version)
			return err
		}
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "mm %s: %s is available. Run mm update to install it.\n", engine.Version, r.Version)
		return err
	}
	var res UpdateResult
	if c, err := api.Dial(layout); err == nil {
		err = c.Do(ctx, http.MethodPost, "/v1/update", nil, &res)
		var apiErr *api.Error
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			err = errNoDaemonUpdate // a daemon from before self-update
		}
		if err == nil {
			return printUpdate(out, res, true)
		}
		if !errors.Is(err, errNoDaemonUpdate) {
			return err
		}
	}
	exe, err := cfg.Executable()
	if err != nil {
		return err
	}
	res, _, err = install(ctx, cfg, layout, exe)
	if err != nil {
		return err
	}
	return printUpdate(out, res, false)
}

var errNoDaemonUpdate = errors.New("the running daemon cannot update itself")

func printUpdate(out io.Writer, res UpdateResult, daemon bool) error {
	var msg string
	switch res.State {
	case "up_to_date":
		msg = fmt.Sprintf("mm %s is up to date.", res.Current)
	case "installed":
		switch {
		case !daemon:
			msg = fmt.Sprintf("Installed mm %s. The background service uses it after its next restart (mm stop; it starts again at login or from the Desktop).", res.Latest)
		case res.Waiting != "":
			msg = fmt.Sprintf("Installed mm %s. The background service restarts into it when idle (now: %s).", res.Latest, res.Waiting)
		default:
			msg = fmt.Sprintf("Installed mm %s. The background service is restarting into it.", res.Latest)
		}
	case "disabled":
		msg = "This mm does not update itself: " + res.Message
	default:
		msg = res.Message
	}
	_, err := fmt.Fprintln(out, msg)
	return err
}
