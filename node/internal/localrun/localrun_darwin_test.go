package localrun

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The wrapper re-executes os.Executable() as "run-exec"; under go test that
// is this binary, so route that private entry point like cmd/mm does.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "run-exec" {
		code, err := Command(os.Args[1:])
		if err != nil {
			os.Stderr.WriteString("mm: " + err.Error() + "\n")
		}
		os.Exit(code)
	}
	os.Unsetenv("MM_RUN_ACTIVE")
	os.Exit(m.Run())
}

func sh(script string) []string { return []string{"/bin/sh", "-c", script} }

func runJob(t *testing.T, dir string, o options) (int, error) {
	t.Helper()
	return run(dir, o, make(chan os.Signal, 1))
}

func waitFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never appeared", path)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func records(t *testing.T, dir string) []string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func TestParse(t *testing.T) {
	ok := []struct {
		args          []string
		wait, timeout time.Duration
	}{
		{[]string{"--heavy", "--", "make"}, 300 * time.Second, 0},
		{[]string{"--exclusive", "--wait-ms", "0", "--timeout-ms", "1500", "--", "x", "--heavy"}, 0, 1500 * time.Millisecond},
		{[]string{"--heavy", "--", "cargo", "build", "-j4"}, 300 * time.Second, 0},
		{[]string{"--heavy", "--", "cargo", "build", "--jobs", "2"}, 300 * time.Second, 0},
		{[]string{"--heavy", "--", "/usr/bin/cargo", "test", "--", "-j16"}, 300 * time.Second, 0},
	}
	for _, c := range ok {
		o, err := parse(c.args)
		if err != nil || o.wait != c.wait || o.timeout != c.timeout || len(o.argv) == 0 {
			t.Errorf("parse(%q) = %+v, %v", c.args, o, err)
		}
	}
	bad := [][]string{
		{"--", "make"},
		{"--heavy", "make"},
		{"--heavy", "--"},
		{"--heavy", "--", ""},
		{"--heavy", "--exclusive", "--", "make"},
		{"--heavy", "extra", "--", "make"},
		{"--heavy", "--wait-ms", "-1", "--", "make"},
		{"--heavy", "--timeout-ms", "1e3", "--", "make"},
		{"--heavy", "--timeout-ms", "99999999999999999", "--", "make"},
		{"--heavy", "--", "cargo", "build", "-j8"},
		{"--heavy", "--", "cargo", "build", "-rvj8"},
		{"--heavy", "--", "cargo", "build", "-j"},
		{"--heavy", "--", "cargo", "build", "--jobs=0"},
		{"--heavy", "--", "cargo", "build", "--jobs", "-1"},
	}
	for _, args := range bad {
		if _, err := parse(args); err == nil {
			t.Errorf("parse(%q) accepted", args)
		}
	}
}

func TestExitStatusPassesThrough(t *testing.T) {
	t.Setenv("CARGO_BUILD_JOBS", "")
	dir := t.TempDir()
	if code, err := runJob(t, dir, options{argv: sh("exit 7")}); code != 7 || err != nil {
		t.Fatalf("exit 7: got %d, %v", code, err)
	}
	if code, err := runJob(t, dir, options{argv: sh("kill -TERM $$")}); code != 128+int(syscall.SIGTERM) || err != nil {
		t.Fatalf("self TERM: got %d, %v", code, err)
	}
	out := filepath.Join(dir, "env")
	if code, err := runJob(t, dir, options{argv: sh(`printf '%s %s' "$MM_RUN_ACTIVE" "$CARGO_BUILD_JOBS" > ` + out)}); code != 0 || err != nil {
		t.Fatalf("env: got %d, %v", code, err)
	}
	if b, _ := os.ReadFile(out); string(b) != "1 4" {
		t.Fatalf("child env = %q, want MM_RUN_ACTIVE=1 CARGO_BUILD_JOBS=4", b)
	}
	if left := records(t, dir); len(left) != 0 {
		t.Fatalf("records left behind: %v", left)
	}
}

func TestSlotIsExclusive(t *testing.T) {
	dir := t.TempDir()
	started, release, done := filepath.Join(dir, "a.start"), filepath.Join(dir, "a.release"), filepath.Join(dir, "a.done")
	first := make(chan int, 1)
	go func() {
		code, _ := runJob(t, dir, options{argv: sh("touch " + started + "; while [ ! -f " + release + " ]; do sleep 0.02; done; touch " + done)})
		first <- code
	}()
	waitFile(t, started)

	// A contender that may not wait is deferred without running.
	marker := filepath.Join(dir, "b.ran")
	code, err := runJob(t, dir, options{argv: sh("touch " + marker)})
	if code != 75 || err == nil || err.Error() != "deferred" || exists(marker) {
		t.Fatalf("contender: got %d, %v, ran=%v", code, err, exists(marker))
	}
	if left := records(t, dir); len(left) != 1 {
		t.Fatalf("deferred contender left records: %v", left)
	}

	// A waiting contender is admitted only after the holder finishes.
	second := make(chan int, 1)
	go func() {
		code, _ := runJob(t, dir, options{argv: sh("test -f " + done + " && touch " + marker), wait: 10 * time.Second})
		second <- code
	}()
	time.Sleep(300 * time.Millisecond)
	if exists(marker) {
		t.Fatal("contender ran while the slot was held")
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := <-first; code != 0 {
		t.Fatalf("holder exit %d", code)
	}
	if code := <-second; code != 0 || !exists(marker) {
		t.Fatalf("waiting contender: exit %d, ran=%v", code, exists(marker))
	}
}

func TestTimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	start := time.Now()
	code, err := runJob(t, dir, options{argv: sh("sleep 30 & echo $! > " + pidFile + "; wait"), timeout: 300 * time.Millisecond})
	if code != 124 || err == nil || err.Error() != "timed out" {
		t.Fatalf("got %d, %v", code, err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("timeout took %s", elapsed)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("grandchild %d outlived the timeout", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A record left by a crashed wrapper keeps the slot while its recorded child
// lives, and is pruned once that incarnation is gone.
func TestOrphanRecordReservesSlot(t *testing.T) {
	dir := t.TempDir()
	orphan := exec.Command("/bin/sleep", "30")
	if err := orphan.Start(); err != nil {
		t.Fatal(err)
	}
	defer orphan.Process.Kill()
	child, err := identify(orphan.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	owner := identity{PID: 999999, UID: os.Getuid(), Started: child.Started}
	now := time.Now().UTC()
	j := job{ID: "ORPHAN", Label: "sleep", State: "active", Owner: owner, Child: &child, Queued: now, Admitted: &now}
	if err := j.save(dir); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "ran")
	if code, _ := runJob(t, dir, options{argv: sh("touch " + marker)}); code != 75 || exists(marker) {
		t.Fatalf("admitted past a live orphan: %d", code)
	}

	// A different incarnation of the same PID is not the recorded child.
	stale := j
	stale.ID = "STALE"
	reused := child
	reused.Started = child.Started.Add(-time.Hour)
	stale.Child = &reused
	if err := stale.save(dir); err != nil {
		t.Fatal(err)
	}
	list, err := jobs(dir, false)
	if err != nil || len(list) != 1 || list[0].ID != "ORPHAN" {
		t.Fatalf("jobs = %+v, %v", list, err)
	}
	if !exists(stale.path(dir)) {
		t.Fatal("read-only listing pruned a record")
	}

	orphan.Process.Kill()
	orphan.Wait()
	if code, err := runJob(t, dir, options{argv: sh("touch " + marker)}); code != 0 || err != nil || !exists(marker) {
		t.Fatalf("after orphan exit: %d, %v", code, err)
	}
	if left := records(t, dir); len(left) != 0 {
		t.Fatalf("stale records not pruned: %v", left)
	}
}

func TestInvalidRecordRefusesAdmission(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bogus.json"), []byte(`{"id":"other","state":"active"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, err := runJob(t, dir, options{argv: []string{"true"}}); code != 1 || err == nil {
		t.Fatalf("got %d, %v", code, err)
	}
}

// The workload never starts unless the wrapper published its identity.
func TestRunExecRequiresAdmission(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	cmd := exec.Command(os.Args[0], append([]string{"run-exec"}, sh("touch "+marker)...)...)
	cmd.ExtraFiles = []*os.File{r}
	out, err := cmd.CombinedOutput()
	r.Close()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), "missing run admission") {
		t.Fatalf("run-exec without admission: %v, %s", err, out)
	}
	if exists(marker) {
		t.Fatal("workload ran without admission")
	}
}

func TestTop(t *testing.T) {
	dir := t.TempDir()
	saved := stateDir
	stateDir = func() (string, error) { return dir, nil }
	defer func() { stateDir = saved }()

	if err := Top([]string{"--yaml"}, new(bytes.Buffer)); err == nil {
		t.Fatal("Top accepted an unknown flag")
	}
	var buf bytes.Buffer
	if err := Top([]string{"--json"}, &buf); err != nil {
		t.Fatal(err)
	}
	var idle struct {
		Jobs     []job  `json:"jobs"`
		Pressure string `json:"pressure"`
	}
	if !strings.HasPrefix(buf.String(), `{"jobs":[],"pressure":"`) {
		t.Fatalf("idle JSON = %s", buf.String())
	}
	if err := json.Unmarshal(buf.Bytes(), &idle); err != nil {
		t.Fatal(err)
	}
	switch idle.Pressure {
	case "normal", "warning", "critical", "unknown":
	default:
		t.Fatalf("pressure = %q", idle.Pressure)
	}
	buf.Reset()
	if err := Top(nil, &buf); err != nil || !strings.Contains(buf.String(), "No local jobs.") {
		t.Fatalf("idle text = %q, %v", buf.String(), err)
	}

	started, release := filepath.Join(dir, "start"), filepath.Join(dir, "release")
	done := make(chan int, 1)
	go func() {
		code, _ := runJob(t, dir, options{argv: sh("touch " + started + "; while [ ! -f " + release + " ]; do sleep 0.02; done")})
		done <- code
	}()
	defer func() { os.WriteFile(release, nil, 0o600); <-done }()
	waitFile(t, started)

	buf.Reset()
	if err := Top([]string{"--json"}, &buf); err != nil {
		t.Fatal(err)
	}
	var busy struct {
		Jobs []map[string]any `json:"jobs"`
	}
	if err := json.Unmarshal(buf.Bytes(), &busy); err != nil || len(busy.Jobs) != 1 {
		t.Fatalf("busy JSON = %s, %v", buf.String(), err)
	}
	got := busy.Jobs[0]
	if got["state"] != "active" || got["label"] != "sh" || got["child"] == nil || got["admittedAt"] == nil || got["owner"] == nil {
		t.Fatalf("job = %v", got)
	}
	for _, leak := range []string{"argv", "env", release} {
		if strings.Contains(buf.String(), leak) {
			t.Fatalf("top JSON leaks %q: %s", leak, buf.String())
		}
	}
	buf.Reset()
	if err := Top(nil, &buf); err != nil || !strings.Contains(buf.String(), "active") || !strings.Contains(buf.String(), "sh") {
		t.Fatalf("busy text = %q, %v", buf.String(), err)
	}
}
