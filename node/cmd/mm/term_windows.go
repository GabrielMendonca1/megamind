package main

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	setConsoleMode   = kernel32.NewProc("SetConsoleMode")
	screenBufferInfo = kernel32.NewProc("GetConsoleScreenBufferInfo")
)

// termSize is how many cells the window of f has, and false when it is no console.
func termSize(f *os.File) (width, height int, ok bool) {
	var info struct {
		size, cursor             [2]int16
		attributes               uint16
		left, top, right, bottom int16
		largest                  [2]int16
	}
	if f == nil {
		return 0, 0, false
	}
	done, _, _ := screenBufferInfo.Call(f.Fd(), uintptr(unsafe.Pointer(&info)))
	runtime.KeepAlive(&info)
	width, height = int(info.right)-int(info.left)+1, int(info.bottom)-int(info.top)+1
	return width, height, done != 0 && width > 0 && height > 0
}

// consoleMode takes bits off the mode of a console, puts others on, and says how to undo it.
func consoleMode(f *os.File, off, on uint32) (func(), error) {
	var was uint32
	if err := syscall.GetConsoleMode(syscall.Handle(f.Fd()), &was); err != nil {
		return nil, err
	}
	if done, _, err := setConsoleMode.Call(f.Fd(), uintptr(was&^off|on)); done == 0 {
		return nil, err
	}
	return func() { _, _, _ = setConsoleMode.Call(f.Fd(), uintptr(was)) }, nil
}

// termRaw makes the console give each key at once, named as on other systems, and
// says how to undo it. A console from before Windows 10 cannot.
func termRaw() (func(), error) {
	const processedInput, lineInput, echoInput, quickEdit, extendedFlags, virtualInput = 0x1, 0x2, 0x4, 0x40, 0x80, 0x200
	const processedOutput, virtualOutput = 0x1, 0x4
	screen, err := consoleMode(os.Stdout, 0, processedOutput|virtualOutput)
	if err != nil {
		return nil, errors.New("this console is too old")
	}
	keys, err := consoleMode(os.Stdin, processedInput|lineInput|echoInput|quickEdit, extendedFlags|virtualInput)
	if err != nil {
		screen()
		return nil, err
	}
	return func() { keys(); screen() }, nil
}

// termResized: a Windows console tells nobody. workScreen looks four times a second.
func termResized() <-chan os.Signal { return nil }

func stdinTerminal() bool {
	var mode uint32
	err := syscall.GetConsoleMode(syscall.Handle(os.Stdin.Fd()), &mode)
	return err == nil
}
