package engine

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// EvalSymlinks does not necessarily return the spelling stored on disk.
// Prefer exact entries (including on case-sensitive APFS volumes), then
// match case-insensitively only for a path already resolved by the OS.
func realFolderCase(path string) (string, error) {
	if runtime.GOOS == "windows" {
		return longFolderPath(path)
	}
	if runtime.GOOS != "darwin" {
		return path, nil
	}
	volume := filepath.VolumeName(path)
	current := strings.ToUpper(volume) + string(filepath.Separator)
	for part := range strings.SplitSeq(strings.TrimPrefix(path[len(volume):], string(filepath.Separator)), string(filepath.Separator)) {
		if part == "" {
			continue
		}
		entries, err := os.ReadDir(current)
		if err != nil {
			return "", err
		}
		name := ""
		for _, entry := range entries {
			if entry.Name() == part {
				name = part
				break
			}
			if strings.EqualFold(entry.Name(), part) {
				name = entry.Name()
			}
		}
		if name == "" {
			return "", os.ErrNotExist
		}
		current = filepath.Join(current, name)
	}
	return current, nil
}

// Resolve existing ancestors of a future path, keeping its not-yet-created
// suffix. Existing roots and directories always get their on-disk spelling.
func canonicalOnboardPath(path string) (string, error) {
	if !NativeFolder(path) {
		return "", errors.New("not a local path")
	}
	path = filepath.Clean(path)
	var suffix []string
	for dir := path; ; dir = filepath.Dir(dir) {
		real, err := filepath.EvalSymlinks(dir)
		if err == nil {
			if !NativeFolder(real) {
				return "", errors.New("not a local path")
			}
			real, err = realFolderCase(real)
			if err != nil {
				return "", err
			}
			for i := len(suffix) - 1; i >= 0; i-- {
				real = filepath.Join(real, suffix[i])
			}
			return real, nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(dir) == dir {
			return "", err
		}
		suffix = append(suffix, filepath.Base(dir))
	}
}

func insideOnboardBase(base, target string) bool {
	if !NativeFolder(base) || !NativeFolder(target) {
		return false
	}
	for component := range strings.SplitSeq(filepath.ToSlash(target), "/") {
		if component == ".." {
			return false
		}
	}
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(target))
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

func overlapOnboardPath(a, b string) bool { return within(a, b) || within(b, a) }
