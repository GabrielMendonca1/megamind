package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"megamind/node/internal/api"
	"megamind/node/internal/fake"
	"megamind/node/internal/paths"
	"megamind/node/internal/update"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// buildMM builds this command as a testing-channel release of version.
func buildMM(t *testing.T, dir, version string) []byte {
	t.Helper()
	out := filepath.Join(dir, "mm-"+version)
	if runtime.GOOS == "windows" {
		out += ".exe"
	}
	ld := fmt.Sprintf("-X megamind/node/internal/engine.Version=%s -X megamind/node/internal/engine.ReleaseChannel=testing", version)
	cmd := exec.Command("go", "build", "-tags", "testing", "-trimpath", "-ldflags", ld, "-o", out, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", version, err, msg)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A running daemon finds a newer signed release on the (fake) release page, waits
// while a delivery is in flight, swaps the binary, restarts into the new
// version and loses no message. Then a release that fails its health check
// is rolled back and never installed again.
func TestSelfUpdateEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("builds mm three times")
	}
	asset := update.Asset(runtime.GOOS, runtime.GOARCH)
	if asset == "" {
		t.Skip("no mm release for this platform")
	}
	work := t.TempDir()
	builds := map[string][]byte{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, v := range []string{"1.0.0", "1.0.1", "1.0.2"} {
		wg.Go(func() {
			data := buildMM(t, work, v)
			mu.Lock()
			builds[v] = data
			mu.Unlock()
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}

	rel := fake.NewReleases()
	t.Cleanup(rel.Close)
	rel.Publish("1.0.0", "testing", map[string][]byte{asset: builds["1.0.0"]})
	key := filepath.Join(work, "release.pub.pem")
	if err := os.WriteFile(key, rel.PublicKeyPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(work, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rel.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(work, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(bin, "mm")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	if err := os.WriteFile(exe, builds["1.0.0"], 0o755); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(work, "home")
	layout := paths.New(home)
	env := append(os.Environ(),
		"MEGAMIND_HOME="+home, "MEGAMIND_VAULT=file", "MEGAMIND_DIRECTORY_URL=",
		"MEGAMIND_TEST_UPDATE_URL="+rel.Origin(), "MEGAMIND_TEST_CA="+ca, "MM_TEST_PUBLIC_KEY="+key, "MEGAMIND_TEST_UPDATE_EVERY=300ms",
		"MEGAMIND_TEST_UPDATE_UNHEALTHY=1.0.2", "MEGAMIND_AUTO_UPDATE=")
	logs := &syncBuffer{}
	daemon := exec.Command(exe, "daemon")
	daemon.Env, daemon.Stdout, daemon.Stderr = env, logs, logs
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = daemon.Wait(); close(exited) }()
	t.Cleanup(func() {
		if c, err := api.Dial(layout); err == nil {
			_ = c.Do(context.Background(), "POST", "/v1/shutdown", nil, nil)
		}
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			_ = daemon.Process.Kill()
		}
		if t.Failed() || testing.Verbose() {
			t.Logf("daemon log:\n%s", logs.String())
		}
	})

	eventually := func(what string, limit time.Duration, f func() bool) {
		t.Helper()
		for deadline := time.Now().Add(limit); !f(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s\n%s", what, logs.String())
			}
		}
	}
	var client *api.Client
	running := func(version string) func() bool {
		return func() bool {
			c, err := api.Dial(layout)
			if err != nil || c.Endpoint.Version != version {
				return false
			}
			client = c
			return true
		}
	}
	eventually("daemon 1.0.0 up", 20*time.Second, running("1.0.0"))
	firstPID := client.Endpoint.PID
	ctx := context.Background()
	call := func(method, path string, body, out any) {
		t.Helper()
		if err := client.Do(ctx, method, path, body, out); err != nil {
			t.Fatalf("%s %s: %v\n%s", method, path, err, logs.String())
		}
	}
	const a, b = "01000000-0000-4000-8000-0000000000aa", "01000000-0000-4000-8000-0000000000bb"
	cwd := t.TempDir()
	openBoth := func() {
		for _, id := range []string{a, b} {
			call("POST", "/v1/sessions", map[string]any{"session_id": id, "cwd": cwd, "pid": os.Getpid(), "harness": "pi"}, nil)
		}
	}
	send := func(body string) {
		var out struct{ ID string }
		call("POST", "/v1/local/messages", map[string]any{"from_session_id": b, "to_session_id": a, "body": body}, &out)
		if out.ID == "" {
			t.Fatalf("message %q not accepted", body)
		}
	}
	type delivery struct {
		Token string
		Items []struct{ Key, Text string }
	}
	deliver := func() delivery {
		var d delivery
		call("GET", "/v1/sessions/"+a+"/deliveries", nil, &d)
		return d
	}
	openBoth()
	send("first, handed out before the update")
	inFlight := deliver()
	if len(inFlight.Items) != 1 || !strings.Contains(inFlight.Items[0].Text, "first") || inFlight.Token == "" {
		t.Fatalf("first delivery: %+v", inFlight)
	}

	// 1.0.1 is published while the delivery is not acknowledged yet.
	rel.Publish("1.0.1", "testing", map[string][]byte{asset: builds["1.0.1"]})
	eventually("restart held for the delivery", 20*time.Second, func() bool {
		return strings.Contains(logs.String(), "restart waits: 1 delivery in flight")
	})
	if out, err := exec.Command(exe, "version").Output(); err != nil || strings.TrimSpace(string(out)) != "1.0.1" {
		t.Fatalf("installed binary: %q %v", out, err)
	}
	if prev, err := os.ReadFile(update.Previous(exe, runtime.GOOS == "windows")); err != nil || !bytes.Equal(prev, builds["1.0.0"]) {
		t.Fatalf("previous binary not kept: %v", err)
	}
	time.Sleep(time.Second)
	if c, err := api.Dial(layout); err != nil || c.Endpoint.Version != "1.0.0" {
		t.Fatalf("the daemon restarted with a delivery in flight: %+v %v", c, err)
	}
	send("second, sent while the update waits")
	call("POST", "/v1/sessions/"+a+"/deliveries/ack", map[string]string{"token": inFlight.Token}, nil)

	eventually("daemon restarted on 1.0.1", 30*time.Second, running("1.0.1"))
	if runtime.GOOS != "windows" && client.Endpoint.PID != firstPID {
		t.Fatalf("exec keeps the PID launchd watches: %d then %d", firstPID, client.Endpoint.PID)
	}
	// The Agent re-opens its session when mm restarts (agent/extensions/agent/mm.ts).
	openBoth()
	after := deliver()
	if len(after.Items) != 1 || !strings.Contains(after.Items[0].Text, "second") {
		t.Fatalf("after the restart: want only the second message, got %+v", after)
	}
	call("POST", "/v1/sessions/"+a+"/deliveries/ack", map[string]string{"token": after.Token}, nil)
	if again := deliver(); len(again.Items) != 0 {
		t.Fatalf("acknowledged items came back: %+v", again)
	}
	eventually("1.0.1 committed", 20*time.Second, func() bool {
		return strings.Contains(logs.String(), "now on 1.0.1 (from 1.0.0)") && !update.ReadMarker(markerPath(layout)).Pending()
	})

	// 1.0.2 fails its health check: back to 1.0.1, and 1.0.2 stays out.
	rel.Publish("1.0.2", "testing", map[string][]byte{asset: builds["1.0.2"]})
	eventually("1.0.2 rolled back", 40*time.Second, func() bool {
		return strings.Contains(logs.String(), "1.0.2 failed its health check") && update.ReadMarker(markerPath(layout)).Bad == "1.0.2"
	})
	eventually("daemon back on 1.0.1", 30*time.Second, running("1.0.1"))
	if out, err := exec.Command(exe, "version").Output(); err != nil || strings.TrimSpace(string(out)) != "1.0.1" {
		t.Fatalf("binary after rollback: %q %v", out, err)
	}
	downloads := rel.Gets("1.0.2/" + asset)
	time.Sleep(2 * time.Second)
	if rel.Gets("1.0.2/"+asset) != downloads || downloads != 1 {
		t.Fatalf("a version that failed was downloaded again: %d then %d", downloads, rel.Gets("1.0.2/"+asset))
	}
	if c, err := api.Dial(layout); err != nil || c.Endpoint.Version != "1.0.1" {
		t.Fatalf("daemon after rollback: %+v %v", c, err)
	}
	var st struct{ Version string }
	call("GET", "/v1/status", nil, &st)
	if st.Version != "1.0.1" {
		t.Fatalf("status %+v", st)
	}
	raw, _ := json.Marshal(update.ReadMarker(markerPath(layout)))
	t.Logf("marker after the test: %s", raw)
}
