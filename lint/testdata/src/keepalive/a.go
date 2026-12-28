package keepalive

import (
	"runtime"
	"unsafe"
)

type LazyProc struct{}

func (*LazyProc) Call(...uintptr) uintptr { return 0 }

var read *LazyProc

func lost(name *uint16) {
	read.Call(uintptr(unsafe.Pointer(name)), 1) // want `nothing keeps name`
}

func before(name *uint16) {
	runtime.KeepAlive(name)
	read.Call(uintptr(unsafe.Pointer(name))) // want `nothing keeps name`
}

func kept(name *uint16) {
	var out struct{ size int }
	buf := make([]byte, 10)
	read.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&out)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	runtime.KeepAlive(name)
	runtime.KeepAlive(&out)
	runtime.KeepAlive(buf)
}

func said(out *byte) {
	// lint:keepalive the memory is the system's, not ours
	read.Call(uintptr(unsafe.Pointer(out)))
}
