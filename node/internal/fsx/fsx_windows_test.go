//go:build windows

package fsx

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"unsafe"
)

func TestProtectDirReplacesExplicitGrants(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hosts")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	icacls := filepath.Join(os.Getenv("SystemRoot"), "System32", "icacls.exe")
	if out, err := exec.Command(icacls, dir, "/grant", "*S-1-1-0:(OI)(CI)(R)").CombinedOutput(); err != nil {
		t.Fatalf("grant Everyone access to fixture: %v: %s", err, out)
	}
	if err := ProtectDir(dir); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(dir, "record.json")
	if err := WriteFile(record, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, record} {
		name, err := syscall.UTF16PtrFromString(path)
		if err != nil {
			t.Fatal(err)
		}
		// SECURITY_DESCRIPTOR_RELATIVE: DACL offset at byte 16.
		get := syscall.NewLazyDLL("advapi32.dll").NewProc("GetFileSecurityW")
		var size uint32
		_, _, _ = get.Call(uintptr(unsafe.Pointer(name)), 4, 0, 0, uintptr(unsafe.Pointer(&size)))
		if size < 20 {
			t.Fatalf("missing security descriptor for %s", path)
		}
		sd := make([]byte, size)
		ok, _, err := get.Call(uintptr(unsafe.Pointer(name)), 4, uintptr(unsafe.Pointer(&sd[0])), uintptr(size), uintptr(unsafe.Pointer(&size)))
		if ok == 0 {
			t.Fatal(err)
		}
		dacl := binary.LittleEndian.Uint32(sd[16:20])
		if dacl == 0 || uint64(dacl)+8 > uint64(len(sd)) {
			t.Fatalf("missing DACL for %s", path)
		}
		// ACL header: ACE count at byte 4. Only the user ACE may remain.
		if n := binary.LittleEndian.Uint16(sd[dacl+4 : dacl+6]); n != 1 {
			t.Errorf("%s: got %d ACL entries, want 1", path, n)
		}
	}
}
