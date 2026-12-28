package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"megamind/node/internal/box"
	"megamind/node/internal/fsx"
	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
)

func TestMain(m *testing.M) {
	if script := os.Getenv("MM_TEST_NODE_SCRIPT"); script != "" && len(os.Args) > 1 && os.Args[1] == script {
		fmt.Printf("%d\n", os.Getpid())
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "box" { // the shell of a team, as mm box
		os.Exit(box.Main(os.Args[2:]))
	}
	if len(os.Args) == 2 && os.Args[1] == "agent-host" {
		publish := fsx.WriteFile
		if barrier := os.Getenv("MM_TEST_PUBLISH_BARRIER"); barrier != "" {
			publish = func(path string, data []byte) error {
				var record hostRecord
				if err := json.Unmarshal(data, &record); err != nil {
					return err
				}
				if err := fsx.WriteFile(barrier+".pid", []byte(fmt.Sprint(record.Agent.PID))); err != nil {
					return err
				}
				for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
					if _, err := os.Stat(barrier); err == nil {
						return fsx.WriteFile(path, data)
					}
				}
				return errors.New("test did not release publication")
			}
		}
		if err := runAgentHost(os.Stdin, publish); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// The launcher and the Agent are real subprocesses. Only the Agent's RPC
// implementation is replaced: it exits on stdin EOF, as Pi does.
func TestHeadlessProcessHelper(t *testing.T) {
	switch os.Getenv("MM_TEST_PROCESS") {
	case "launcher":
		exe, err := os.Executable()
		must(t, err)
		t.Setenv("MEGAMIND_AGENT_COMMAND", exe)
		t.Setenv("MEGAMIND_AGENT_ARGS", "-test.run=^TestHeadlessProcessHelper$")
		t.Setenv("MM_TEST_PROCESS", "agent")
		root := os.Getenv("MM_TEST_ROOT")
		h := &Headless{Layout: paths.New(root)}
		defer h.Close()
		handle, err := h.Start(Launch{CommandID: "survivor", Cwd: root, Input: "test prompt"})
		must(t, err)
		fmt.Println(handle)
		// lint:testclock a process that lives until the test ends it
		time.Sleep(30 * time.Second) // the test kills this launcher without cleanup
	case "wrapper":
		exe, err := os.Executable()
		must(t, err)
		t.Setenv("MM_TEST_PROCESS", "wrapped-agent")
		cmd := exec.Command(exe, "-test.run=^TestHeadlessProcessHelper$")
		if os.Getenv("MM_TEST_ESCAPE_GROUP") == "1" {
			Detach(cmd)
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		_ = cmd.Run()
	case "wrapped-agent":
		// Exercise SIGKILL escalation on Unix, not just a cooperative exit.
		signal.Ignore(syscall.SIGTERM)
		fmt.Printf("%d %s\n", os.Getpid(), time.Now().Format(time.RFC3339Nano))
		// lint:testclock a process that lives until the test ends it
		time.Sleep(30 * time.Second)
	case "agent":
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err == nil {
			fmt.Print(line)
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
}

func TestHeadlessStopAfterLauncherDies(t *testing.T) {
	root := t.TempDir()
	layout := paths.New(root)
	restarted := &Headless{Layout: layout}
	t.Cleanup(restarted.Close)
	exe, err := os.Executable()
	must(t, err)
	cmd := exec.Command(exe, "-test.run=^TestHeadlessProcessHelper$")
	cmd.Env = append(os.Environ(), "MM_TEST_PROCESS=launcher", "MM_TEST_ROOT="+root)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	// A watchdog bounds the read if the launcher never reports its handle.
	watchdog := time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() })
	defer watchdog.Stop()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatalf("read launcher handle: %v", err)
	}
	birth := time.Now()
	var pid int
	if _, err := fmt.Sscanf(line, "headless:%d", &pid); err != nil {
		t.Fatalf("bad handle %q", line)
	}
	logPath := filepath.Join(layout.Logs(), "agent-survivor.log")
	waitFor(t, func() bool {
		data, _ := os.ReadFile(logPath)
		return string(data) == "{\"message\":\"test prompt\",\"type\":\"prompt\"}\n"
	})
	must(t, cmd.Process.Kill())
	_ = cmd.Wait()
	// lint:testclock an Agent that ends with its launcher does so soon after it
	time.Sleep(300 * time.Millisecond)
	if p, err := lookupProcess(context.Background(), pid); err != nil || p.birth.IsZero() {
		t.Fatalf("the Agent ended with the launcher: %+v %v", p, err)
	}
	if err := restarted.Stop(context.Background(), pid, birth.Add(-time.Minute)); err != ErrNotLaunched {
		t.Fatalf("Stop with wrong birth = %v", err)
	}
	// A duplicate delivery must find the live Agent without launching anything.
	t.Setenv("MEGAMIND_AGENT_COMMAND", filepath.Join(root, "nonexistent"))
	if handle, err := restarted.Start(Launch{CommandID: "survivor"}); err != nil || handle != fmt.Sprintf("headless:%d", pid) {
		t.Fatalf("duplicate Start after restart = %q, %v", handle, err)
	}
	e, err := New(Options{Layout: layout, Launcher: restarted, Hostname: "test-host"})
	must(t, err)
	args, err := json.Marshal(CloseArgs{SessionID: "survivor-session", PID: pid, PIDBirth: birth})
	must(t, err)
	started := time.Now()
	result := e.runners.executeOperator(context.Background(), &runner{account: accA, slug: "lumen"},
		remote.Command{ID: "close-survivor", Kind: "close", Args: args}, started.Add(hostStopTimeout+2*hostControlTimeout))
	if !result.OK {
		log, err := os.ReadFile(logPath)
		t.Fatalf("operator close after restart in %s: %+v; fixture host log %q (read error: %v)", time.Since(started), result, log, err)
	}
	waitFor(t, func() bool {
		_, err := os.Stat(filepath.Join(layout.State, "hosts", "survivor.json"))
		return os.IsNotExist(err)
	})
}

func TestHeadlessAdoptsAgentAfterStartupTimeout(t *testing.T) {
	root := t.TempDir()
	barrier := filepath.Join(root, "publish")
	t.Setenv("MM_TEST_PUBLISH_BARRIER", barrier)
	exe, err := os.Executable()
	must(t, err)
	t.Setenv("MEGAMIND_AGENT_COMMAND", exe)
	t.Setenv("MEGAMIND_AGENT_ARGS", "-test.run=^TestHeadlessProcessHelper$")
	t.Setenv("MM_TEST_PROCESS", "agent")
	layout := paths.New(root)
	h := &Headless{Layout: layout}
	l := Launch{CommandID: "slow-start", Cwd: root}
	_, err = h.start(l, time.Second)
	if err == nil {
		t.Fatal("expected timeout while publication is paused")
	}
	data, err := os.ReadFile(barrier + ".pid")
	if err != nil {
		t.Fatalf("host did not start Agent before timeout: %v", err)
	}
	want := "headless:" + string(data)
	must(t, os.WriteFile(barrier, nil, 0o600))
	restarted := &Headless{Layout: layout}
	t.Cleanup(restarted.Close)
	if got, err := restarted.Start(l); err != nil || got != want {
		t.Fatalf("retry got %q, %v; want original Agent %s", got, err, want)
	}
	restarted.Close()
	waitFor(t, func() bool {
		_, err := os.Stat(filepath.Join(layout.State, "hosts", "slow-start.json"))
		return os.IsNotExist(err)
	})
}

func waitFor(t *testing.T, ready func() bool) {
	t.Helper()
	// Windows runners tear processes down slowly under load (CI 47659189530).
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		if ready() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for subprocess")
}
