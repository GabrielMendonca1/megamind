//go:build windows

package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const processQueryLimitedInformation = 0x1000

func lockLanding(string) (*os.File, error) { return nil, errors.New("no box on Windows") }

func groupAgent(*exec.Cmd) {} // taskkill follows the Windows process tree.

func killGroup(context.Context, int, time.Time) {} // Windows runs no teams.

func liveProcessBirth(proc syscall.Handle) (time.Time, error) {
	var birth, exit, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(proc, &birth, &exit, &kernel, &user); err != nil {
		return time.Time{}, err
	}
	if exit != (syscall.Filetime{}) {
		return time.Time{}, os.ErrProcessDone
	}
	return time.Unix(0, birth.Nanoseconds()), nil
}

func lookupProcess(ctx context.Context, pid int) (processInfo, error) {
	proc, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err == syscall.Errno(87) { // ERROR_INVALID_PARAMETER: no such PID
		return processInfo{}, os.ErrProcessDone
	}
	if err != nil {
		return processInfo{}, err
	}
	defer syscall.CloseHandle(proc)
	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return processInfo{}, err
	}
	defer syscall.CloseHandle(snapshot)
	entry := syscall.ProcessEntry32{Size: uint32(unsafe.Sizeof(syscall.ProcessEntry32{}))}
	for err = syscall.Process32First(snapshot, &entry); err == nil; err = syscall.Process32Next(snapshot, &entry) {
		if err := ctx.Err(); err != nil {
			return processInfo{}, err
		}
		if entry.ProcessID != uint32(pid) {
			continue
		}
		birth, err := liveProcessBirth(proc)
		if err != nil {
			return processInfo{}, err
		}
		return processInfo{parent: int(entry.ParentProcessID), birth: birth}, nil
	}
	return processInfo{}, err
}

// readStartedProcess: Windows does not show another process's environment, and
// mm cannot end an Agent there (terminateProcess): such a session stays the
// person's.
func readStartedProcess(context.Context, int) (startedProcess, error) {
	return startedProcess{}, nil
}

func reapAgent(cmd *exec.Cmd, mu *sync.Mutex, reaped *bool) {
	_ = cmd.Wait()
	mu.Lock()
	*reaped = true
	mu.Unlock()
}

func stopAgentTree(ctx context.Context, proc *os.Process, _ int) error {
	root := os.Getenv("SystemRoot")
	if !filepath.IsAbs(root) {
		return errors.New("missing Windows system root for taskkill")
	}
	// Retain the original process handle while taskkill uses its numeric PID,
	// so a concurrent Wait cannot allow that PID to be recycled.
	var result error
	if err := proc.WithHandle(func(handle uintptr) {
		if _, result = liveProcessBirth(syscall.Handle(handle)); result != nil {
			return
		}
		result = exec.CommandContext(ctx, filepath.Join(root, "System32", "taskkill.exe"),
			"/PID", strconv.Itoa(proc.Pid), "/T", "/F").Run()
	}); err != nil {
		return err
	}
	return result
}

// terminateProcess: Windows has no polite signal for a console Agent of
// another terminal; mm does not end it.
func terminateProcess(int) error { return errOwnerCloseUnsupported }
