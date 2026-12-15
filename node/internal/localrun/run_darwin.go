package localrun

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"megamind/node/internal/fsx"
)

func run(dir string, o options, sig <-chan os.Signal) (int, error) {
	owner, err := identify(os.Getpid())
	if err != nil {
		return 1, err
	}
	label := strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '_'
	}, filepath.Base(o.argv[0]))
	j := job{ID: rand.Text(), Label: label, Owner: owner, State: "queued", Queued: time.Now().UTC()}
	if err := j.save(dir); err != nil {
		return 1, err
	}
	defer fsx.Remove(j.path(dir))
	deadline := time.Now().Add(o.wait)
	for first := true; first || time.Now().Before(deadline); first = false {
		// fsx opens this stable inode close-on-exec. Never unlink the lock,
		// and never hand it to the workload, even through the exec gate.
		lock, err := fsx.TryLock(filepath.Join(dir, "slot.lock"))
		if err == nil {
			list, err := jobs(dir, true)
			if err != nil {
				lock.Unlock()
				return 1, err
			}
			if len(list) > 0 && list[0].ID == j.ID {
				defer lock.Unlock()
				return launch(dir, j, o, sig)
			}
			lock.Unlock()
		} else if !errors.Is(err, fsx.ErrLocked) {
			return 1, err
		}
		if first && o.wait > 0 {
			fmt.Fprintln(os.Stderr, "mm: queued")
		}
		select {
		case s := <-sig:
			return 128 + int(s.(syscall.Signal)), nil
		case <-time.After(min(100*time.Millisecond, time.Until(deadline))):
		}
	}
	return 75, errors.New("deferred")
}

func launch(dir string, j job, o options, sig <-chan os.Signal) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 1, err
	}
	// Record the group leader before it can exec. A wrapper crash before
	// publication closes the pipe; a later crash leaves a verifiable orphan.
	r, w, err := os.Pipe()
	if err != nil {
		return 1, err
	}
	defer w.Close()
	p, err := os.StartProcess(exe, append([]string{exe, "run-exec"}, o.argv...), &os.ProcAttr{
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr, r},
		Sys:   &syscall.SysProcAttr{Setpgid: true},
	})
	r.Close()
	if err != nil {
		return 1, err
	}
	defer p.Release()
	child, err := identify(p.Pid)
	if err == nil {
		now := time.Now().UTC()
		j.State, j.Child, j.Admitted = "active", &child, &now
		err = j.save(dir)
	}
	if err == nil {
		select {
		case s := <-sig:
			return cancel(p, s.(syscall.Signal)), nil
		default:
		}
		_, err = w.Write([]byte{1})
	}
	if err != nil {
		p.Kill()
		p.Wait()
		return 1, err
	}
	return wait(p, o.timeout, sig)
}

// Poll and reap in the same goroutine that signals the group. Until Wait4
// reaps it, even an exited leader reserves the PGID through escalation.
func wait(p *os.Process, timeout time.Duration, sig <-chan os.Signal) (int, error) {
	deadline := time.Now().Add(timeout)
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(p.Pid, &status, syscall.WNOHANG, nil)
		if err != nil && !errors.Is(err, syscall.EINTR) {
			return 1, err
		}
		if pid == p.Pid {
			if status.Signaled() {
				return 128 + int(status.Signal()), nil
			}
			return status.ExitStatus(), nil
		}
		delay := 20 * time.Millisecond
		if timeout > 0 {
			delay = min(delay, time.Until(deadline))
			if delay <= 0 {
				cancel(p, syscall.SIGTERM)
				return 124, errors.New("timed out")
			}
		}
		select {
		case s := <-sig:
			return cancel(p, s.(syscall.Signal)), nil
		case <-time.After(delay):
		}
	}
}

func cancel(p *os.Process, s syscall.Signal) int {
	syscall.Kill(-p.Pid, s)
	time.Sleep(250 * time.Millisecond)
	syscall.Kill(-p.Pid, syscall.SIGKILL)
	p.Wait()
	return 128 + int(s)
}
