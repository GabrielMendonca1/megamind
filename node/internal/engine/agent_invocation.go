package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The npm cmd-shim tail invokes node with a script relative to the shim.
// Recognize that generated form, not arbitrary batch commands.
var npmNodeLine = regexp.MustCompile(`(?mi)^endLocal & goto #_undefined_# 2>NUL \|\| title %COMSPEC% & "%_prog%"[ \t]+"%dp0%\\([^"\r\n%]+)"[ \t]+%\*[ \t]*\r?$`)

func agentInvocation(goos string, lookup func(string) (string, error), exe string, args []string) (string, []string, error) {
	path, err := lookup(exe)
	if err != nil {
		return "", nil, fmt.Errorf("Agent executable %q not found: %w", exe, err)
	}
	if goos != "windows" || (!strings.EqualFold(filepath.Ext(path), ".cmd") && !strings.EqualFold(filepath.Ext(path), ".bat")) {
		return path, args, nil
	}
	// cmd.exe would hide the actual Agent PID from the host. Launch Node
	// directly, or reject an unknown wrapper instead of losing close support.
	path, err = filepath.Abs(path)
	if err != nil {
		return "", nil, err
	}
	shim, err := os.ReadFile(path)
	if err != nil {
		return "", nil, err
	}
	match := npmNodeLine.FindSubmatch(shim)
	if match == nil || !strings.Contains(string(shim), `SET "_prog=%dp0%\node.exe"`) || !strings.Contains(string(shim), `SET "_prog=node"`) {
		return "", nil, fmt.Errorf("unsupported Agent batch wrapper %q; configure the real executable", path)
	}
	dir := filepath.Dir(path)
	script := filepath.Join(dir, filepath.FromSlash(strings.ReplaceAll(string(match[1]), `\`, `/`)))
	if info, err := os.Stat(script); err != nil || !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("Agent script from %q not found: %s", path, script)
	}
	node := filepath.Join(dir, "node.exe")
	if info, err := os.Stat(node); err != nil || !info.Mode().IsRegular() {
		node, err = lookup("node.exe")
		if err != nil {
			return "", nil, fmt.Errorf("node.exe for Agent shim %q not found: %w", path, err)
		}
	}
	return node, append([]string{script}, args...), nil
}
