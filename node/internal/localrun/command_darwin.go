// Package localrun implements the local heavy-job slot, independent of the
// daemon, worktree and Megamind account.
package localrun

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const usage = "usage: mm run (--heavy|--exclusive) [--timeout-ms N] [--wait-ms N] -- command [args...]"

type options struct {
	argv          []string
	wait, timeout time.Duration
}

func parse(args []string) (options, error) {
	sep := slices.Index(args, "--")
	if sep < 1 || sep+1 >= len(args) || args[sep+1] == "" {
		return options{}, errors.New(usage)
	}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	heavy := fs.Bool("heavy", false, "")
	exclusive := fs.Bool("exclusive", false, "")
	waitMS := fs.String("wait-ms", "300000", "")
	timeoutMS := fs.String("timeout-ms", "0", "")
	if err := fs.Parse(args[:sep]); err != nil || fs.NArg() != 0 || *heavy == *exclusive {
		return options{}, errors.New(usage)
	}
	const maxMS = math.MaxInt64 / int64(time.Millisecond)
	wait, waitErr := strconv.ParseInt(*waitMS, 10, 64)
	timeout, timeoutErr := strconv.ParseInt(*timeoutMS, 10, 64)
	if waitErr != nil || timeoutErr != nil || wait < 0 || timeout < 0 || wait > maxMS || timeout > maxMS {
		return options{}, errors.New("wait-ms and timeout-ms must be nonnegative milliseconds within duration range")
	}
	argv := args[sep+1:]
	if filepath.Base(argv[0]) == "cargo" {
		if err := checkCargo(argv[1:]); err != nil {
			return options{}, err
		}
	}
	return options{argv, time.Duration(wait) * time.Millisecond, time.Duration(timeout) * time.Millisecond}, nil
}

// Inspect direct cargo invocations only. Never rewrite arguments or inspect
// arguments passed to the built program or test harness after --.
func checkCargo(args []string) error {
	for i, arg := range args {
		// Short flags can be clustered, for example -rvj8.
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") {
			arg = "-" + strings.TrimLeft(arg[1:], "rvq")
		}
		var value string
		switch {
		case arg == "--":
			return nil
		case arg == "-j" || arg == "--jobs":
			if i+1 < len(args) {
				value = args[i+1]
			}
		case strings.HasPrefix(arg, "-j"):
			value = strings.TrimPrefix(arg[2:], "=")
		case strings.HasPrefix(arg, "--jobs="):
			value = strings.TrimPrefix(arg, "--jobs=")
		default:
			continue
		}
		if !validJobs(value) {
			return errors.New("direct cargo -j/--jobs must be between 1 and 4")
		}
	}
	return nil
}

func validJobs(value string) bool {
	n, err := strconv.Atoi(value)
	return err == nil && n >= 1 && n <= 4
}

// Command returns the status for main to propagate without printing an
// extra error for a nonzero child exit.
func Command(args []string) (int, error) {
	if args[0] == "run-exec" {
		// Private entry point. EOF means the wrapper died before publishing
		// our identity. Never start the workload in that case.
		gate := os.NewFile(3, "admission")
		var b [1]byte
		_, err := io.ReadFull(gate, b[:])
		gate.Close()
		if err != nil || b[0] != 1 || len(args) < 2 {
			return 1, errors.New("missing run admission")
		}
		return execute(args[1:])
	}
	o, err := parse(args[1:])
	if err != nil {
		return 2, err
	}
	if os.Getenv("MM_RUN_ACTIVE") == "1" {
		// Stay in the existing group, subject to the outer timeout.
		return execute(o.argv)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sig)
	dir, err := stateDir()
	if err != nil {
		return 1, err
	}
	return run(dir, o, sig)
}

func execute(argv []string) (int, error) {
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return 127, err
	}
	if !validJobs(os.Getenv("CARGO_BUILD_JOBS")) {
		if err := os.Setenv("CARGO_BUILD_JOBS", "4"); err != nil {
			return 1, err
		}
	}
	if err := os.Setenv("MM_RUN_ACTIVE", "1"); err != nil {
		return 1, err
	}
	return 126, fmt.Errorf("exec %s: %w", filepath.Base(argv[0]), syscall.Exec(path, argv, os.Environ()))
}
