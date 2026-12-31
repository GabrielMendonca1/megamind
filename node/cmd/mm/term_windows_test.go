package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

const consoleChild = "MM_TEST_CONSOLE"

// TestConsoleChild is the program in the console of TestWindowsConsole.
func TestConsoleChild(t *testing.T) {
	if os.Getenv(consoleChild) == "" {
		t.Skip("only in a console of its own")
	}
	w, h, ok := termSize(os.Stdout)
	restore, err := termRaw()
	fmt.Printf("size=%dx%d ok=%v raw=%v ready\r\n", w, h, ok, err)
	if err != nil {
		return
	}
	defer restore()
	keys, more := make(chan string), make(chan struct{})
	close(more)
	go readKeys(os.Stdin, keys, more)
	for k := range keys {
		if fmt.Printf("<%s>", k); k == "q" {
			return
		}
	}
}

// A real console, as a terminal app opens one: its size, and each key at once by
// the name it has on other systems. Without it mm work prints once and ends.
func TestWindowsConsole(t *testing.T) {
	check := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	inRead, inWrite, err := os.Pipe()
	check("pipe", err)
	outRead, outWrite, err := os.Pipe()
	check("pipe", err)
	var console syscall.Handle
	size := uintptr(100 | 30<<16) // COORD, by value
	if r, _, err := kernel32.NewProc("CreatePseudoConsole").Call(size, inRead.Fd(), outWrite.Fd(), 0, uintptr(unsafe.Pointer(&console))); r != 0 {
		t.Fatalf("CreatePseudoConsole: %x %v", r, err)
	}
	var need uintptr
	_, _, _ = kernel32.NewProc("InitializeProcThreadAttributeList").Call(0, 1, 0, uintptr(unsafe.Pointer(&need)))
	list := make([]byte, need)
	if ok, _, err := kernel32.NewProc("InitializeProcThreadAttributeList").Call(uintptr(unsafe.Pointer(&list[0])), 1, 0, uintptr(unsafe.Pointer(&need))); ok == 0 {
		t.Fatal(err)
	}
	const pseudoConsole, extendedStartup = 0x20016, 0x80000
	if ok, _, err := kernel32.NewProc("UpdateProcThreadAttribute").Call(uintptr(unsafe.Pointer(&list[0])), 0, pseudoConsole, uintptr(console), unsafe.Sizeof(console), 0, 0); ok == 0 {
		t.Fatal(err)
	}
	start := struct {
		syscall.StartupInfo
		list *byte
	}{list: &list[0]}
	start.Cb = uint32(unsafe.Sizeof(start))
	start.Flags = syscall.STARTF_USESTDHANDLES // none: not those of the test
	t.Setenv(consoleChild, "1")
	line, err := syscall.UTF16PtrFromString(`"` + os.Args[0] + `" -test.run=^TestConsoleChild$ -test.v=false`)
	check("command", err)
	var child syscall.ProcessInformation
	check("start", syscall.CreateProcess(nil, line, nil, nil, false, extendedStartup, nil, nil, &start.StartupInfo, &child))
	defer func() { _ = syscall.TerminateProcess(child.Process, 1) }()

	got := make(chan string)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := outRead.Read(buf)
			if got <- string(buf[:n]); err != nil {
				return
			}
		}
	}()
	all := ""
	until := func(want string) {
		t.Helper()
		for end := time.After(20 * time.Second); !strings.Contains(all, want); {
			select {
			case more := <-got:
				all += more
			case <-end:
				t.Fatalf("no %q in %q", want, all)
			}
		}
	}
	until("ready")
	if !strings.Contains(all, "size=100x30 ok=true raw=<nil>") {
		t.Fatalf("%q", all)
	}
	for _, k := range [][2]string{{"\x1b[B", "<down>"}, {"n", "<n>"}, {"\r", "<enter>"}, {"\x03", "<quit>"}, {"ç", "<ç>"}, {"q", "<q>"}} {
		_, err := io.WriteString(inWrite, k[0])
		check("write", err)
		until(k[1])
	}
}
