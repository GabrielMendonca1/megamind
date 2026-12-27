// Command unreached fails when a program never runs one of its own functions:
// a handler no route leads to, a restore nobody calls at the start, a check
// that only its test still calls. The tests of such a function stay green.
//
//	cd ../node && GOOS=windows unreached ./cmd/mm
//
// A function that is there for tests says so in its comment, with the reason:
//
//	// lint:testonly <reason>
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

type finding struct {
	Path  string
	Funcs []struct {
		Name     string
		Position struct {
			File string
			Line int
		}
	}
}

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "use: unreached <deadcode program> <package of a program>...")
		os.Exit(2)
	}
	cmd := exec.Command(os.Args[1], append([]string{"-json"}, os.Args[2:]...)...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "unreached:", err)
		os.Exit(2)
	}
	found, err := unreached(out.Bytes(), os.ReadFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "unreached:", err)
		os.Exit(2)
	}
	for _, line := range found {
		fmt.Fprintln(os.Stderr, line)
	}
	if len(found) > 0 {
		os.Exit(1)
	}
}

var testOnly = regexp.MustCompile(`^//\s*lint:testonly\s+\S.*`)

func unreached(raw []byte, read func(string) ([]byte, error)) (found []string, err error) {
	var packages []finding
	if err := json.Unmarshal(raw, &packages); err != nil {
		return nil, err
	}
	for _, p := range packages {
		for _, f := range p.Funcs {
			source, err := read(f.Position.File)
			if err != nil {
				return nil, err
			}
			if !excused(strings.Split(string(source), "\n"), f.Position.Line) {
				found = append(found, fmt.Sprintf("%s:%d: the program never runs %s: call it, or delete it (lint:testonly <reason> if tests need it)", f.Position.File, f.Position.Line, f.Name))
			}
		}
	}
	return found, nil
}

// excused looks at the comment right above the function on line.
func excused(lines []string, line int) bool {
	for i := line - 2; i >= 0 && i < len(lines) && strings.HasPrefix(lines[i], "//"); i-- {
		if testOnly.MatchString(lines[i]) {
			return true
		}
	}
	return false
}
