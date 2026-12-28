package engine

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"megamind/node/internal/fsx"
	"megamind/node/internal/paths"
)

// A host owns the Agent's stdin and process handle. The daemon never signals a
// PID read from disk. A private, authenticated loopback endpoint is used on all
// three OSes (including long roots that cannot fit in a Unix socket address).
type hostSpec struct {
	Root, Path, Token string
	Args              []string
	Launch            Launch
}

type agentIdentity struct {
	PID   int
	Birth time.Time
}

func (a agentIdentity) matches(b agentIdentity) bool {
	return a.PID > 0 && a.PID == b.PID && !b.Birth.IsZero() && a.Birth.Sub(b.Birth).Abs() <= birthTolerance
}

type hostRecord struct {
	Version   int
	CommandID string
	Token     string
	Port      int
	Agent     agentIdentity
	Cwd       string
}

func (h *Headless) hosts() string             { return filepath.Join(h.Layout.State, "hosts") }
func (h *Headless) hostFile(id string) string { return filepath.Join(h.hosts(), id+".json") }
func (h *Headless) hostLock(id string) string { return filepath.Join(h.hosts(), id+".lock") }

// checkHostLock returns fsx.ErrLocked while a host holds its command lock.
func (h *Headless) checkHostLock(id string) error {
	lock, err := fsx.TryLock(h.hostLock(id))
	if err == nil {
		_ = lock.Unlock()
	}
	return err
}

func (h *Headless) readHost(id string) (hostRecord, error) {
	var host hostRecord
	f, err := os.Open(h.hostFile(id))
	if err != nil {
		return host, err
	}
	defer f.Close()
	const maxHostRecord = 64 << 10
	data, err := io.ReadAll(io.LimitReader(f, maxHostRecord+1))
	if err != nil {
		return host, err
	}
	if len(data) > maxHostRecord {
		return host, errors.New("Agent host record too large")
	}
	err = json.Unmarshal(data, &host)
	if err == nil && (host.Version != hostProtocolVersion || host.CommandID != id || len(host.Token) != 64 ||
		host.Port <= 0 || host.Port > 65535 || host.Agent.PID <= 0 || host.Agent.Birth.IsZero()) {
		err = errors.New("invalid Agent host record")
	}
	return host, err
}

// Start implements Launcher. Only the host owns a live Agent. If the daemon
// dies during launch, the next one can still discover the published endpoint.
func (h *Headless) Start(l Launch) (string, error) {
	return h.start(l, 5*time.Second)
}

func (h *Headless) start(l Launch, startupTimeout time.Duration) (string, error) {
	if !validCommandID(l.CommandID) {
		return "", fmt.Errorf("invalid command id %q", l.CommandID)
	}
	if err := fsx.ProtectDir(h.hosts()); err != nil {
		return "", err
	}
	existing := func() (string, bool) {
		if host, err := h.readHost(l.CommandID); err == nil {
			if ok, _ := host.call(context.Background(), agentIdentity{}); ok {
				return fmt.Sprintf("headless:%d", host.Agent.PID), true
			}
		}
		return "", false
	}
	if handle, ok := existing(); ok {
		return handle, nil
	}
	exe, args := agentCommand()
	path, args, err := agentInvocation(runtime.GOOS, exec.LookPath, exe, append(args, l.Args...))
	if err != nil {
		return "", err
	}
	if err := fsx.ProtectDir(h.Layout.Logs()); err != nil {
		return "", err
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	token := randomHex(32)
	data, err := json.Marshal(hostSpec{Root: h.Layout.Root, Path: path, Args: args, Token: token, Launch: l})
	if err != nil {
		return "", err
	}
	logPath := filepath.Join(h.Layout.Logs(), "agent-"+l.CommandID+".log")
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return "", err
	}
	defer logFile.Close()
	cmd := exec.Command(self, "agent-host")
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	Detach(cmd)
	if err := cmd.Start(); err != nil {
		return "", err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	timeout := time.After(startupTimeout)
	for {
		select {
		case err := <-exited:
			// Another host might have won the command lock during a restart.
			if handle, ok := existing(); ok {
				return handle, nil
			}
			if !errors.Is(h.checkHostLock(l.CommandID), fsx.ErrLocked) {
				return "", fmt.Errorf("Agent host exited during startup (%v); see %s", err, logPath)
			}
			// The winner is still starting. Wait for its endpoint, not ours.
			exited = nil
		case <-timeout:
			// This is only a deadline for the caller. Never kill the host:
			// it must either publish the endpoint or kill and reap its child.
			return "", fmt.Errorf("Agent host startup timed out; see %s", logPath)
		case <-poll.C:
			if handle, ok := existing(); ok {
				return handle, nil
			}
		}
	}
}

// visitHosts discovers hosts in the current root on demand, including ones
// from before a daemon restart. Unreachable records never grant kill rights.
func (h *Headless) visitHosts(ctx context.Context, visit func(hostRecord) bool) bool {
	if ctx.Err() != nil {
		return false
	}
	dir, err := os.Open(h.hosts())
	if err != nil {
		return false
	}
	defer dir.Close()
	for ctx.Err() == nil {
		entries, err := dir.ReadDir(32)
		for _, entry := range entries {
			if ctx.Err() != nil {
				return false
			}
			id, ok := strings.CutSuffix(entry.Name(), ".json")
			if !ok || !validCommandID(id) || !entry.Type().IsRegular() {
				continue
			}
			if host, err := h.readHost(id); err == nil && ctx.Err() == nil && visit(host) {
				return true
			}
		}
		if err != nil {
			break
		}
	}
	return false
}

// Stop implements Launcher, including after daemon restart. All records
// share one budget; a nonmatching or unreachable host cannot renew it.
func (h *Headless) Stop(ctx context.Context, pid int, birth time.Time) error {
	if pid <= 0 || birth.IsZero() {
		return ErrNotLaunched
	}
	ctx, cancel := context.WithTimeout(ctx, hostStopTimeout+2*hostControlTimeout)
	defer cancel()
	want := agentIdentity{PID: pid, Birth: birth}
	if h.visitHosts(ctx, func(host hostRecord) bool {
		ok, _ := host.call(ctx, want)
		return ok
	}) {
		return nil
	}
	return cmp.Or(ctx.Err(), ErrNotLaunched)
}

// Owns reports whether a host of this root runs the Agent pid born at birth.
// It reads the host records only; it never contacts or signals a process.
func (h *Headless) Owns(ctx context.Context, pid int, birth time.Time) bool {
	want := agentIdentity{PID: pid, Birth: birth}
	return h.visitHosts(ctx, func(host hostRecord) bool { return host.Agent.matches(want) })
}

// Close explicitly stops this root's headless Agents. Daemon shutdown does
// not call Close: stopping or restarting mm must not end a session.
func (h *Headless) Close() {
	ctx := context.Background()
	h.visitHosts(ctx, func(host hostRecord) bool { _, _ = host.call(ctx, host.Agent); return false })
}

// RunAgentHost is the internal mm agent-host entry point. Launch information
// (including the prompt) arrives over stdin, not argv or a persistent file.
func RunAgentHost(input io.Reader) error {
	return runAgentHost(input, fsx.WriteFile)
}

func runAgentHost(input io.Reader, publish func(string, []byte) error) error {
	var spec hostSpec
	if err := json.NewDecoder(input).Decode(&spec); err != nil {
		return err
	}
	l := spec.Launch
	if !validCommandID(l.CommandID) || !filepath.IsAbs(spec.Root) || len(spec.Token) != 64 {
		return errors.New("invalid Agent host launch")
	}
	h := Headless{Layout: paths.New(spec.Root)}
	// Keep the lock file in place: unlinking a held lock can allow a second
	// host for the same command. Kernel releases the lock even on host death.
	lock, err := fsx.TryLock(h.hostLock(l.CommandID))
	if err != nil {
		return err
	}
	defer lock.Unlock()
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return err
	}
	defer ln.Close()
	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Dir, cmd.Env = l.Cwd, h.agentEnv(l)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr // inherited log, not daemon pipes
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer stdin.Close()
	groupAgent(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), hostControlTimeout)
		defer cancel()
		if err := stopAgentTree(ctx, cmd.Process, 0); err != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}
	ctx, cancel := context.WithTimeout(context.Background(), hostControlTimeout)
	info, err := lookupProcess(ctx, cmd.Process.Pid)
	cancel()
	if err != nil {
		cleanup()
		return fmt.Errorf("identify launched Agent process: %w", err)
	}
	host := hostRecord{Version: hostProtocolVersion, CommandID: l.CommandID, Token: spec.Token, Port: ln.Addr().(*net.TCPAddr).Port,
		Agent: agentIdentity{PID: cmd.Process.Pid, Birth: info.birth}, Cwd: l.Cwd}
	path := h.hostFile(l.CommandID)
	data, _ := json.Marshal(host)
	if err := publish(path, data); err != nil {
		cleanup()
		return err
	}
	defer os.Remove(path)
	served := make(chan struct{})
	var stopMu sync.Mutex
	stopSlot := make(chan struct{}, 1)
	stopped, reaped := false, false
	stop := func(ctx context.Context, want agentIdentity) bool {
		select {
		case stopSlot <- struct{}{}:
			defer func() { <-stopSlot }()
		case <-ctx.Done():
			return false
		}
		stopMu.Lock()
		defer stopMu.Unlock()
		if stopped || reaped || !host.Agent.ownsProcess(ctx, want, lookupProcess) || ctx.Err() != nil {
			return false
		}
		if err := stopAgentTree(ctx, cmd.Process, want.PID); err != nil {
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			fmt.Fprintf(os.Stderr, "stop Agent tree: %v\n", err)
			return false
		}
		stopped = true
		return true
	}
	go func() { defer close(served); host.serve(ln, stop) }()
	defer func() {
		// Let an in-flight stop reply before exiting the host and dropping the log.
		_ = ln.Close()
		<-served
	}()
	if l.Input != "" {
		line, _ := json.Marshal(map[string]string{"type": "prompt", "message": l.Input})
		go func() { _, _ = stdin.Write(append(line, '\n')) }()
	}
	reapAgent(cmd, &stopMu, &reaped)
	return nil
}
