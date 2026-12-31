// Command prtests checks what a pull request does to the tests. It is given
// the commit the pull request starts from:
//
//	go run ./cmd/prtests <base>          names the tests that went away
//	go run ./cmd/prtests -run <base>     also runs the new and changed ones many times
//
// A test that goes away must be named in a commit message, with the reason:
//
//	Removes-test: TestName the feature is gone
//
// PR #29 undid the fix of PR #25 and its test together, and every check stayed
// green. And a test that fails once in twenty runs stops everybody later, so
// it runs forty times here, in random order and with four processors and one.
// A round runs each test once, so a pull request with very many or slow tests
// runs them fewer times instead of reaching the limit of the job.
package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"os/exec"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

func main() {
	args := os.Args[1:]
	run := len(args) > 0 && args[0] == "-run"
	if run {
		args = args[1:]
	}
	if len(args) != 1 {
		fail("usage: prtests [-run] <base>")
	}
	root := strings.TrimSpace(git(".", "rev-parse", "--show-toplevel"))
	base := strings.TrimSpace(git(root, "merge-base", args[0], "HEAD"))
	gone, changed := compare(testsAt(root, base), testsAt(root, "HEAD"))
	said := declared(git(root, "log", "--format=%B", base+"..HEAD"))
	bad := false
	for _, name := range gone {
		if !said[name] {
			bad = true
			fmt.Printf("%s went away. If that is right, say why in a commit message: Removes-test: %s <reason>\n", name, name)
		}
	}
	if bad {
		os.Exit(1)
	}
	if run && !repeat(root, changed) {
		os.Exit(1)
	}
}

// tests is the source of each test, by folder and name.
type tests map[string]map[string]string

// testsAt reads the tests of a commit, without checking it out.
func testsAt(root, commit string) tests {
	out := tests{}
	for _, file := range strings.Split(git(root, "ls-tree", "-r", "--name-only", "-z", commit), "\x00") {
		if strings.HasSuffix(file, "_test.go") && !strings.Contains(file, "testdata/") {
			add(out, path.Dir(file), git(root, "show", commit+":"+file))
		}
	}
	return out
}

func add(to tests, folder, source string) {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "", source, parser.SkipObjectResolution)
	if err != nil {
		return // go vet says so better
	}
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") || fn.Name.Name == "TestMain" {
			continue
		}
		var text bytes.Buffer
		_ = printer.Fprint(&text, set, fn)
		if to[folder] == nil {
			to[folder] = map[string]string{}
		}
		to[folder][fn.Name.Name] = text.String()
	}
}

// compare gives the names that are nowhere any more, and per folder the tests
// that are new or not what they were. A test that moved is neither.
func compare(before, after tests) (gone []string, changed map[string][]string) {
	left, old := map[string]bool{}, map[string]bool{}
	for _, in := range after {
		for name := range in {
			left[name] = true
		}
	}
	for _, in := range before {
		for name, text := range in {
			old[text] = true
			if !left[name] && !slices.Contains(gone, name) {
				gone = append(gone, name)
			}
		}
	}
	slices.Sort(gone)
	changed = map[string][]string{}
	for folder, in := range after {
		for name, text := range in {
			if !old[text] {
				changed[folder] = append(changed[folder], name)
			}
		}
		slices.Sort(changed[folder])
	}
	return gone, changed
}

var declaration = regexp.MustCompile(`(?m)^Removes-test: (Test\w+) +\S.*$`)

func declared(messages string) map[string]bool {
	out := map[string]bool{}
	for _, m := range declaration.FindAllStringSubmatch(messages, -1) {
		out[m[1]] = true
	}
	return out
}

const (
	inAll  = 40               // rounds: each runs every test once, with four processors or one in turn
	budget = 16 * time.Minute // no round starts that would end later: the job ends at 30 (ci.yml)
)

func repeat(root string, changed map[string][]string) bool {
	var folders []string
	for folder, names := range changed {
		module, _, _ := strings.Cut(folder, "/")
		if len(names) == 0 || module == "lint" || module == "installer" {
			continue // lint/run.sh runs the first; the second needs its system
		}
		if os.Getenv("CI") != "" && (module == "node") != (runtime.GOOS == "darwin") {
			continue // the tests of mm need a Mac (ci.yml); the job runs on both
		}
		fmt.Printf("%s: %d new or changed tests\n", folder, len(names))
		folders = append(folders, folder)
	}
	slices.Sort(folders)
	start, longest := time.Now(), time.Duration(0)
	done, failed := rounds(folders, func() bool { return time.Since(start)+longest < budget }, func(folder string, turn int) bool {
		began := time.Now()
		defer func() { longest = max(longest, time.Since(began)) }()
		return round(root, folder, changed[folder], turn)
	})
	if len(folders) > 0 {
		fmt.Printf("each test ran %d times or more, of %d\n", done, inAll)
	}
	for _, folder := range failed {
		fmt.Printf("%s fails\n", folder)
	}
	return len(failed) == 0
}

// rounds runs all folders once whatever the time, and again while there is
// time: a slow folder does not take the turns of the others. One that failed
// is known to fail, and does not run again.
func rounds(folders []string, left func() bool, run func(folder string, turn int) bool) (done int, failed []string) {
	for ; done < inAll; done++ {
		for _, folder := range folders {
			if done > 0 && !left() {
				return done, failed
			}
			if !slices.Contains(failed, folder) && !run(folder, done) {
				failed = append(failed, folder)
			}
		}
	}
	return done, failed
}

func round(root, folder string, names []string, turn int) bool {
	module, rest, _ := strings.Cut(folder, "/")
	args := []string{"test", "-count=1", []string{"-cpu=4", "-cpu=1"}[turn%2], "-shuffle=on", "-timeout=20m", "-run=^(" + strings.Join(names, "|") + ")$"}
	if module == "server" {
		args = append(args, "-tags=testing")
	}
	if runtime.GOOS == "linux" {
		args = append(args, "-race")
	}
	cmd := exec.Command("go", append(args, "./"+rest)...)
	if module == "node" { // the race detector on macOS needs this script
		cmd = exec.Command("./race.sh", append(args[1:], "./"+rest)...)
	}
	cmd.Dir, cmd.Stdout, cmd.Stderr = path.Join(root, module), os.Stdout, os.Stderr
	return cmd.Run() == nil
}

func git(dir string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Stderr = dir, os.Stderr
	out, err := cmd.Output()
	if err != nil {
		fail(fmt.Sprintf("git %s: %v", strings.Join(args, " "), err))
	}
	return string(out)
}

func fail(text string) {
	fmt.Fprintln(os.Stderr, text)
	os.Exit(2)
}
