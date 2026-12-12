package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"megamind/node/internal/api"
	"megamind/node/internal/fsx"
	"megamind/node/internal/mcp"
	"megamind/node/internal/paths"
)

// approveDaemon serves the daemon routes mm onboard approve uses, issuing
// tokens in the real approval store of layout.
func approveDaemon(t *testing.T) (paths.Layout, *atomic.Int32) {
	t.Helper()
	t.Setenv("MEGAMIND_HOME", t.TempDir())
	layout, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if err := fsx.ProtectDir(layout.State); err != nil {
		t.Fatal(err)
	}
	lock, err := fsx.TryLock(layout.LockFile())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Unlock() })
	var issued atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer local-fixture" {
			w.WriteHeader(401)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/status":
			fmt.Fprintf(w, `{"pid":%d,"root":%q,"version":"fixture"}`, os.Getpid(), layout.Root)
		case "POST /v1/onboard/approve":
			var in struct {
				PlanID string `json:"plan_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			tok, err := mcp.IssueApproval(layout.State, in.PlanID)
			if err != nil {
				w.WriteHeader(400)
				return
			}
			issued.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]string{"plan_id": in.PlanID, "approval_token": tok})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	ep, _ := json.Marshal(api.Endpoint{URL: s.URL, Token: "local-fixture", PID: os.Getpid()})
	if err := fsx.WriteFile(layout.APIFile(), ep); err != nil {
		t.Fatal(err)
	}
	return layout, &issued
}

func TestOnboardApproveIssuesPlanBoundToken(t *testing.T) {
	layout, issued := approveDaemon(t)
	terminal := true
	defer func(f func(io.Reader) bool) { inputIsTerminal = f }(inputIsTerminal)
	inputIsTerminal = func(io.Reader) bool { return terminal }

	var out bytes.Buffer
	for _, answer := range []string{"", "n\n", "no\n"} {
		if err := onboard(layout, []string{"approve", "plan-1"}, strings.NewReader(answer), &out, &out); err == nil {
			t.Fatalf("answer %q approved", answer)
		}
	}
	terminal = false
	if err := onboard(layout, []string{"approve", "plan-1"}, strings.NewReader("y\n"), &out, &out); err == nil {
		t.Fatal("approved without a terminal")
	}
	if issued.Load() != 0 {
		t.Fatalf("token issued without confirmation: %d", issued.Load())
	}
	for _, args := range [][]string{{"approve"}, {"approve", "a", "b"}, {"approve", "--yes"}} {
		if err := onboard(layout, args, strings.NewReader("y\n"), &out, &out); err == nil || !strings.Contains(err.Error(), "mm onboard approve <plan_id>") {
			t.Fatalf("%v: %v", args, err)
		}
	}

	terminal = true
	out.Reset()
	if err := onboard(layout, []string{"approve", "plan-1"}, strings.NewReader("y\n"), &out, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	tok := lines[len(lines)-1]
	if !strings.Contains(out.String(), "plan-1") || !strings.Contains(out.String(), "Approve? [y/N]") {
		t.Fatalf("no confirmation prompt: %s", out.String())
	}
	if err := mcp.ConsumeApproval(layout.State, "plan-2", tok); !errors.Is(err, mcp.ErrApprovalRejected) {
		t.Fatalf("token accepted for another plan: %v", err)
	}
	if err := mcp.ConsumeApproval(layout.State, "plan-1", tok); err != nil {
		t.Fatalf("printed token rejected: %v", err)
	}
	if err := mcp.ConsumeApproval(layout.State, "plan-1", tok); !errors.Is(err, mcp.ErrApprovalRejected) {
		t.Fatalf("token reused: %v", err)
	}
}
