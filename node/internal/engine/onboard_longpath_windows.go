package engine

import (
	"path/filepath"
	"syscall"
)

// Expand DOS aliases before doing lexical comparisons between the profile,
// scan roots, and excluded folders. EvalSymlinks has already resolved links
// and case; GetLongPathName also works when TEMP itself used an 8.3 spelling.
func longFolderPath(path string) (string, error) {
	const extended = `\\?\`
	p, err := syscall.UTF16PtrFromString(extended + filepath.Clean(path))
	if err != nil {
		return "", err
	}
	buffer := make([]uint16, 260)
	for {
		n, err := syscall.GetLongPathName(p, &buffer[0], uint32(len(buffer)))
		if err != nil {
			return "", err
		}
		if n < uint32(len(buffer)) {
			long := syscall.UTF16ToString(buffer[:n])
			if len(long) >= len(extended) && long[:len(extended)] == extended {
				long = long[len(extended):]
			}
			return long, nil
		}
		buffer = make([]uint16, n+1)
	}
}
