//go:build windows

package vault

import (
	"errors"
	"runtime"
	"syscall"
	"unsafe"
)

// Wincred stores generic credentials in the Windows Credential Manager of
// the current user (CRED_PERSIST_LOCAL_MACHINE: this user, this computer).
type Wincred struct{ ns string }

func native(ns string) Vault { return &Wincred{ns: ns} }

// Name implements Vault.
func (w *Wincred) Name() string { return "windows-credential-manager" }

var (
	advapi32       = syscall.NewLazyDLL("advapi32.dll")
	procCredReadW  = advapi32.NewProc("CredReadW")
	procCredWriteW = advapi32.NewProc("CredWriteW")
	procCredDelete = advapi32.NewProc("CredDeleteW")
	procCredFree   = advapi32.NewProc("CredFree")
)

const (
	credTypeGeneric         = 1
	credPersistLocalMachine = 2
	errorNotFound           = syscall.Errno(1168)
)

// credential mirrors CREDENTIALW.
type credential struct {
	Flags              uint32
	Type               uint32
	TargetName         *uint16
	Comment            *uint16
	LastWritten        syscall.Filetime
	CredentialBlobSize uint32
	CredentialBlob     *byte
	Persist            uint32
	AttributeCount     uint32
	Attributes         uintptr
	TargetAlias        *uint16
	UserName           *uint16
}

func (w *Wincred) target(key string) (*uint16, error) {
	return syscall.UTF16PtrFromString(service + ":" + w.ns + "/" + key)
}

// Get implements Vault.
func (w *Wincred) Get(key string) (string, error) {
	if !validKey(key) {
		return "", errKey
	}
	target, err := w.target(key)
	if err != nil {
		return "", err
	}
	var out *credential
	r, _, e := procCredReadW.Call(uintptr(unsafe.Pointer(target)), credTypeGeneric, 0, uintptr(unsafe.Pointer(&out)))
	runtime.KeepAlive(target)
	runtime.KeepAlive(&out)
	if r == 0 {
		if errors.Is(e, errorNotFound) {
			return "", ErrNotFound
		}
		return "", e
	}
	// lint:keepalive the memory is of the system, which this call gives back
	defer procCredFree.Call(uintptr(unsafe.Pointer(out)))
	if out.CredentialBlobSize == 0 {
		return "", nil
	}
	blob := unsafe.Slice(out.CredentialBlob, out.CredentialBlobSize)
	return string(append([]byte(nil), blob...)), nil
}

// Set implements Vault.
func (w *Wincred) Set(key, value string) error {
	if !validKey(key) {
		return errKey
	}
	target, err := w.target(key)
	if err != nil {
		return err
	}
	user, _ := syscall.UTF16PtrFromString(service)
	blob := []byte(value)
	c := credential{Type: credTypeGeneric, TargetName: target, Persist: credPersistLocalMachine, UserName: user, CredentialBlobSize: uint32(len(blob))}
	if len(blob) > 0 {
		c.CredentialBlob = &blob[0]
	}
	r, _, e := procCredWriteW.Call(uintptr(unsafe.Pointer(&c)), 0)
	runtime.KeepAlive(&c)
	runtime.KeepAlive(target)
	runtime.KeepAlive(user)
	runtime.KeepAlive(blob)
	if r == 0 {
		return e
	}
	return nil
}

// Delete implements Vault.
func (w *Wincred) Delete(key string) error {
	if !validKey(key) {
		return errKey
	}
	target, err := w.target(key)
	if err != nil {
		return err
	}
	r, _, e := procCredDelete.Call(uintptr(unsafe.Pointer(target)), credTypeGeneric, 0)
	runtime.KeepAlive(target)
	if r == 0 && !errors.Is(e, errorNotFound) {
		return e
	}
	return nil
}
