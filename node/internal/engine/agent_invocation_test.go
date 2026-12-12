package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const npmPiShim = `@ECHO off
GOTO start
:find_dp0
SET dp0=%~dp0
EXIT /b
:start
SETLOCAL
CALL :find_dp0
IF EXIST "%dp0%\node.exe" (
  SET "_prog=%dp0%\node.exe"
) ELSE (
  SET "_prog=node"
  SET PATHEXT=%PATHEXT:;.JS;=;%
)
endLocal & goto #_undefined_# 2>NUL || title %COMSPEC% & "%_prog%"  "%dp0%\node_modules\@earendil-works\pi-coding-agent\dist\cli.js" %*
`

func writeNpmShim(t *testing.T, dir string) (shim, script string) {
	t.Helper()
	shim = filepath.Join(dir, "pi.cmd")
	script = filepath.Join(dir, "node_modules", "@earendil-works", "pi-coding-agent", "dist", "cli.js")
	if err := os.MkdirAll(filepath.Dir(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shim, []byte(strings.ReplaceAll(npmPiShim, "\n", "\r\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	return shim, script
}

func TestWindowsNPMShimRunsNodeDirectly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "npm bin")
	shim, script := writeNpmShim(t, dir)
	pathNode := filepath.Join(t.TempDir(), "node.exe")
	lookup := func(name string) (string, error) {
		switch name {
		case "pi":
			return shim, nil
		case "node.exe":
			return pathNode, nil
		default:
			return "", fmt.Errorf("unexpected executable %q", name)
		}
	}
	for _, adjacent := range []bool{false, true} {
		node := pathNode
		if adjacent {
			node = filepath.Join(dir, "node.exe")
			if err := os.WriteFile(node, nil, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		path, args, err := agentInvocation("windows", lookup, "pi", []string{"--mode", "rpc"})
		if err != nil || path != node || !slices.Equal(args, []string{script, "--mode", "rpc"}) {
			t.Fatalf("invocation = %q %q (%v), want %q %q --mode rpc", path, args, err, node, script)
		}
	}
}

func TestAgentIdentityMatchesReportedPIDAndBirth(t *testing.T) {
	birth := time.Now()
	launched := agentIdentity{PID: 42, Birth: birth}
	for _, tc := range []struct {
		reported agentIdentity
		want     bool
	}{
		{agentIdentity{42, birth.Add(-time.Second)}, true},
		{agentIdentity{42, birth.Add(6 * time.Second)}, false},
		{agentIdentity{43, birth}, false},
		{agentIdentity{42, time.Time{}}, false},
	} {
		if got := launched.matches(tc.reported); got != tc.want {
			t.Errorf("matches(%+v) = %v, want %v", tc.reported, got, tc.want)
		}
	}
}
