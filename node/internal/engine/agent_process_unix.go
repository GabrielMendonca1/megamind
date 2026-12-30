//go:build !windows

package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func groupAgent(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil { // a box may already have a private network
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// The push inherits this lock: if mm dies, settlement waits for Git too.
func lockLanding(folder string) (*os.File, error) {
	d, err := os.Open(folder)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// killGroup kills what is left of a process group that a process began then. Its
// number stays taken while one member lives, so only a live leader can be
// somebody else's.
func killGroup(ctx context.Context, group int, began time.Time) {
	if leader, err := lookupProcess(ctx, group); err == nil && leader.birth.Sub(began).Abs() > 5*time.Second {
		return
	} else if err != nil && !errors.Is(err, os.ErrProcessDone) {
		return
	}
	_ = syscall.Kill(-group, syscall.SIGKILL)
}

// BSD and Linux ps both expose the fields used here. Use fixed paths,
// locale and zone rather than trusting PATH or user-specific formatting.
func processTable(ctx context.Context, args ...string) ([]byte, error) {
	var out []byte
	var err error
	for _, path := range []string{"/bin/ps", "/usr/bin/ps"} {
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
		out, err = cmd.Output()
		if !errors.Is(err, os.ErrNotExist) {
			break
		}
	}
	return out, err
}

func lookupProcess(ctx context.Context, pid int) (processInfo, error) {
	out, err := processTable(ctx, "-o", "ppid=", "-o", "stat=", "-o", "lstart=", "-p", strconv.Itoa(pid))
	if err != nil {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return processInfo{}, os.ErrProcessDone
		}
		return processInfo{}, fmt.Errorf("read process table with ps: %w", err)
	}
	fields := strings.Fields(string(out))
	if len(fields) >= 2 && strings.HasPrefix(fields[1], "Z") {
		return processInfo{}, os.ErrProcessDone
	}
	if len(fields) != 7 {
		return processInfo{}, errors.New("invalid process table row from ps")
	}
	parent, err := strconv.Atoi(fields[0])
	if err != nil {
		return processInfo{}, err
	}
	birth, err := time.Parse(time.ANSIC, strings.Join(fields[2:], " "))
	return processInfo{parent: parent, birth: birth}, err
}

// readStartedProcess reads who started pid. On macOS ps shows the environment
// of the user's own processes; Linux has it in /proc.
func readStartedProcess(ctx context.Context, pid int) (startedProcess, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	id := strconv.Itoa(pid)
	out, err := processTable(ctx, "-ww", "-o", "ppid=", "-o", "tty=", "-o", "comm=", "-p", id)
	if err != nil {
		return startedProcess{}, err
	}
	// The path comes last: it may contain spaces.
	fields := strings.Fields(string(out))
	if len(fields) < 3 {
		return startedProcess{}, errors.New("invalid process table row from ps")
	}
	parent, err := strconv.Atoi(fields[0])
	if err != nil {
		return startedProcess{}, err
	}
	p := startedProcess{parent: parent, path: strings.Join(fields[2:], " ")}
	if !strings.HasPrefix(fields[1], "?") && fields[1] != "-" {
		p.tty = fields[1]
	}
	if runtime.GOOS == "darwin" {
		out, err = processTable(ctx, "-E", "-ww", "-o", "command=", "-p", id)
	} else {
		out, err = os.ReadFile("/proc/" + id + "/environ")
	}
	if err == nil {
		p.env = " " + strings.ReplaceAll(strings.TrimSpace(string(out)), "\x00", " ") + " "
	}
	return p, nil
}

// reapAgent is the only waiter after the host publishes. Wait4 must never
// consume the leader while a stop holds the mutex: even as a zombie, the
// unreaped leader reserves the numeric PGID through escalation.
func reapAgent(cmd *exec.Cmd, mu *sync.Mutex, reaped *bool) {
	defer cmd.Process.Release()
	for {
		mu.Lock()
		pid, err := syscall.Wait4(cmd.Process.Pid, nil, syscall.WNOHANG, nil)
		done := pid > 0 || (err != nil && !errors.Is(err, syscall.EINTR))
		*reaped = done
		mu.Unlock()
		if done {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The caller must prevent reaping until this returns. A zero reported PID
// means startup failed and only an immediate group kill is needed.
func stopAgentTree(ctx context.Context, proc *os.Process, reportedPID int) error {
	pgid, err := syscall.Getpgid(proc.Pid)
	if err != nil {
		return err
	}
	if pgid != proc.Pid {
		return errors.New("Agent is not its process group leader")
	}
	if reportedPID == 0 {
		return syscall.Kill(-pgid, syscall.SIGKILL)
	}
	reportedGroup, err := syscall.Getpgid(reportedPID)
	if err != nil {
		return err
	}
	if reportedGroup != pgid {
		return errors.New("reported Agent is outside the launch process group")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(250 * time.Millisecond):
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		// macOS can return EPERM when TERM left only zombies in the
		// pinned group. Do not ignore EPERM if any live member remains.
		if !errors.Is(err, syscall.EPERM) || !groupExited(ctx, pgid) {
			return err
		}
	}
	// A successful signal only means it was sent. Wait for the reported
	// process to exit, and do not claim success if it escaped or is stuck.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		_, err := lookupProcess(ctx, reportedPID)
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func groupExited(ctx context.Context, pgid int) bool {
	out, err := processTable(ctx, "-ax", "-o", "pgid=", "-o", "stat=")
	if err != nil || len(out) == 0 {
		return false
	}
	want := strconv.Itoa(pgid)
	for row := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(row)
		if len(fields) != 2 || (fields[0] == want && !strings.HasPrefix(fields[1], "Z")) {
			return false
		}
	}
	return true
}

// terminateProcess asks one process to end (SIGTERM), as a terminal's close
// does. The caller checked that pid is the session's own process.
func terminateProcess(pid int) error {
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
