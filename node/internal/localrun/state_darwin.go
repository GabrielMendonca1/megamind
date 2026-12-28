package localrun

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"megamind/node/internal/fsx"
)

// Ask Darwin rather than using HOME, TMPDIR or a persona-specific root.
// A variable only so tests can point it at a private directory.
var stateDir = func() (string, error) {
	cmd := exec.Command("/usr/bin/getconf", "DARWIN_USER_DIR")
	cmd.Env = []string{"LC_ALL=C"}
	b, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("locate Darwin user directory: %w", err)
	}
	base := strings.TrimSpace(string(b))
	if !filepath.IsAbs(base) {
		return "", errors.New("missing Darwin user directory")
	}
	dir := filepath.Join(base, "megamind-run-v1")
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return "", fmt.Errorf("unsafe run directory %s", dir)
	}
	// POSIX mode alone does not override an inherited macOS ACL.
	if err := exec.Command("/bin/chmod", "-N", dir).Run(); err != nil {
		return "", fmt.Errorf("clear run directory ACL: %w", err)
	}
	return dir, nil
}

type identity struct {
	PID     int       `json:"pid"`
	UID     int       `json:"uid"`
	Started time.Time `json:"startedAt"`
}

// Read only identity columns. Batch the whole queue into one ps snapshot,
// always including ourselves so an all-stale queue isn't a ps error.
func identities(pids []string) (map[int]identity, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	pids = append(pids, strconv.Itoa(os.Getpid()))
	cmd := exec.CommandContext(ctx, "/bin/ps", "-p", strings.Join(pids, ","), "-o", "pid=,ruid=,stat=,lstart=")
	cmd.Env = []string{"LC_ALL=C", "TZ=UTC"}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("read process identities: %w", err)
	}
	result := make(map[int]identity)
	for row := range strings.Lines(string(out)) {
		f := strings.Fields(row)
		if len(f) != 8 {
			return nil, errors.New("unexpected ps result")
		}
		if strings.HasPrefix(f[2], "Z") {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil {
			return nil, err
		}
		uid, err := strconv.Atoi(f[1])
		if err != nil {
			return nil, err
		}
		started, err := time.Parse(time.ANSIC, strings.Join(f[3:], " "))
		if err != nil {
			return nil, err
		}
		result[pid] = identity{pid, uid, started}
	}
	return result, nil
}

func identify(pid int) (identity, error) {
	all, err := identities([]string{strconv.Itoa(pid)})
	if err != nil {
		return identity{}, err
	}
	id, ok := all[pid]
	if !ok {
		return identity{}, os.ErrProcessDone
	}
	return id, nil
}

type job struct {
	ID       string     `json:"id"`
	Label    string     `json:"label"`
	State    string     `json:"state"`
	Owner    identity   `json:"owner"`
	Child    *identity  `json:"child,omitempty"`
	Queued   time.Time  `json:"queuedAt"`
	Admitted *time.Time `json:"admittedAt,omitempty"`
}

func (j job) process() identity {
	if j.Child != nil {
		return *j.Child
	}
	return j.Owner
}

func (j job) path(dir string) string { return filepath.Join(dir, j.ID+".json") }

func (j job) save(dir string) error {
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return fsx.WriteFile(j.path(dir), b)
}

// The flock serializes admission. An active record also reserves the slot
// after the wrapper dies, but only for the recorded child incarnation.
// Only the lock holder can prune: top could otherwise unlink a record while
// it is being atomically promoted from queued to active.
func jobs(dir string, prune bool) ([]job, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var records []job
	var pids []string
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") || !e.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var j job
		if err := json.Unmarshal(b, &j); err != nil {
			return nil, err
		}
		if j.ID+".json" != e.Name() || j.process().PID <= 0 ||
			!(j.State == "queued" && j.Child == nil || j.State == "active" && j.Child != nil) {
			return nil, errors.New("invalid run metadata")
		}
		records = append(records, j)
		pids = append(pids, strconv.Itoa(j.process().PID))
	}
	if len(records) == 0 {
		return []job{}, nil
	}
	live := records[:0]
	current, err := identities(pids)
	if err != nil {
		return nil, err
	}
	for _, j := range records {
		want := j.process()
		if current[want.PID] == want {
			live = append(live, j)
		} else if prune {
			if err := fsx.Remove(j.path(dir)); err != nil {
				return nil, err
			}
		}
	}
	// Validated states sort active before queued, then FIFO with an ID tie-break.
	slices.SortFunc(live, func(a, b job) int {
		return cmp.Or(strings.Compare(a.State, b.State), a.Queued.Compare(b.Queued), strings.Compare(a.ID, b.ID))
	})
	return live, nil
}

// Advisory only. No admission or execution path samples memory pressure.
func pressure() string {
	v, err := syscall.SysctlUint32("kern.memorystatus_vm_pressure_level")
	if err != nil {
		return "unknown"
	}
	return cmp.Or(map[uint32]string{1: "normal", 2: "warning", 4: "critical"}[v], "unknown")
}

// Top reports the local job snapshot.
func Top(args []string, out io.Writer) error {
	if len(args) > 1 || len(args) == 1 && args[0] != "--json" {
		return errors.New("usage: mm top [--json]")
	}
	dir, err := stateDir()
	if err != nil {
		return err
	}
	list, err := jobs(dir, false)
	if err != nil {
		return err
	}
	p := pressure()
	if len(args) == 1 {
		return json.NewEncoder(out).Encode(struct {
			Jobs     []job  `json:"jobs"`
			Pressure string `json:"pressure"`
		}{list, p})
	}
	fmt.Fprintf(out, "Memory pressure: %s (advisory)\n", p)
	if len(list) == 0 {
		fmt.Fprintln(out, "No local jobs.")
	}
	for _, j := range list {
		fmt.Fprintf(out, "%s  %-6s  pid %-6d  %s\n", j.ID, j.State, j.process().PID, j.Label)
	}
	return nil
}
