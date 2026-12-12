//go:build darwin || (linux && (amd64 || arm64))

package engine

import (
	"path/filepath"
	"strings"
	"syscall"
)

const onboardDirFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC

// Walk from / with O_NOFOLLOW at every component. O_NOFOLLOW on a single
// absolute open would only protect the last component.
func openOnboardParent(path string) (int, error) {
	fd, err := syscall.Open("/", onboardDirFlags, 0)
	if err != nil {
		return -1, err
	}
	for part := range strings.SplitSeq(strings.TrimPrefix(path, "/"), "/") {
		if part == "" {
			continue
		}
		next, err := onboardOpenat(fd, part)
		syscall.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

func onboardFDIdentity(fd int) ([2]uint64, error) {
	var st syscall.Stat_t
	err := syscall.Fstat(fd, &st)
	return [2]uint64{uint64(st.Dev), uint64(st.Ino)}, err
}

func sameOnboardNamedParent(fd int, path string) bool {
	expected, err := onboardFDIdentity(fd)
	if err != nil {
		return false
	}
	other, err := openOnboardParent(path)
	if err != nil {
		return false
	}
	defer syscall.Close(other)
	found, err := onboardFDIdentity(other)
	return err == nil && found == expected
}

func onboardEntryIdentity(parent int, name string) *[2]uint64 {
	var st syscall.Stat_t
	if err := onboardFstatat(parent, name, &st); err != nil {
		return nil
	}
	return &[2]uint64{uint64(st.Dev), uint64(st.Ino)}
}

func sameOnboardEntry(parent int, name string, expected [2]uint64) bool {
	id := onboardEntryIdentity(parent, name)
	return id != nil && *id == expected
}

func pinnedOnboardRename(from, to string, expected [2]uint64, override func(string, string) error, afterSnapshot func(string, string)) (onboardRenameResult, error) {
	srcParent, dstParent := filepath.Dir(from), filepath.Dir(to)
	srcName, dstName := filepath.Base(from), filepath.Base(to)
	src, err := openOnboardParent(srcParent)
	if err != nil {
		return onboardRenameResult{outcome: onboardNotRenamed}, changedDuringMove
	}
	defer syscall.Close(src)
	dst, err := openOnboardParent(dstParent)
	if err != nil {
		return onboardRenameResult{outcome: onboardNotRenamed}, changedDuringMove
	}
	defer syscall.Close(dst)
	leaf, err := onboardOpenat(src, srcName)
	if err != nil {
		return onboardRenameResult{outcome: onboardNotRenamed}, changedDuringMove
	}
	defer syscall.Close(leaf)
	id, err := onboardFDIdentity(leaf)
	if err != nil || id != expected || !sameOnboardNamedParent(src, srcParent) || !sameOnboardNamedParent(dst, dstParent) || !sameOnboardEntry(src, srcName, expected) {
		return onboardRenameResult{outcome: onboardNotRenamed}, changedDuringMove
	}
	if override != nil {
		err = override(from, to)
	} else {
		err = onboardRenameat(src, srcName, dst, dstName)
	}
	if err != nil {
		if !sameOnboardEntry(src, srcName, expected) || !sameOnboardNamedParent(src, srcParent) || !sameOnboardNamedParent(dst, dstParent) {
			return onboardRenameResult{outcome: onboardNotRenamed}, changedDuringMove
		}
		return onboardRenameResult{outcome: onboardNotRenamed}, err
	}
	// Capture the entry moved by the kernel as soon as rename returns. An
	// unrelated entry exchanged in before this stat cannot be distinguished.
	moved := onboardEntryIdentity(dst, dstName)
	misplaced := func(observed *[2]uint64, path string) (onboardRenameResult, error) {
		return onboardRenameResult{outcome: onboardMisplaced, misplaced: &onboardMisplacement{
			OnboardMove: OnboardMove{From: from, To: to}, Expected: expected, Moved: moved, Observed: observed, ObservedAt: path,
		}}, changedDuringMove
	}
	if moved == nil {
		return misplaced(nil, to)
	}
	if afterSnapshot != nil {
		afterSnapshot(from, to)
	}
	parentsMatch := sameOnboardNamedParent(dst, dstParent) && sameOnboardNamedParent(src, srcParent)
	// Re-read immediately before deciding whether to reverse. Never put
	// a different entry back, even when the source name is free.
	current := onboardEntryIdentity(dst, dstName)
	if current == nil || *current != *moved {
		return misplaced(current, to)
	}
	if *moved == expected && parentsMatch {
		return onboardRenameResult{outcome: onboardRenamed}, nil
	}
	if err := onboardRenameat(dst, dstName, src, srcName); err != nil {
		return misplaced(onboardEntryIdentity(src, srcName), from)
	}
	current = onboardEntryIdentity(src, srcName)
	if current == nil || *current != *moved {
		return misplaced(current, from)
	}
	return onboardRenameResult{outcome: onboardReverted}, changedDuringMove
}
