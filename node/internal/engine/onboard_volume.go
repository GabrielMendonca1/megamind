package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
)

func (onboardOS) Volume(path string) (string, error) { return onboardVolume(path) }
func (onboardOS) Rename(from, to string) error       { return onboardRename(from, to) }

const crossVolume = "cross_volume"

// The destination may not exist yet. Its volume is the volume of the nearest
// existing ancestor (which may itself be a mount point).
func onboardCrossVolume(fsys OnboardFS, from, to string) (bool, error) {
	if !strings.EqualFold(filepath.VolumeName(from), filepath.VolumeName(to)) {
		return true, nil
	}
	volumes, ok := fsys.(interface{ Volume(string) (string, error) })
	if !ok {
		volumes = onboardOS{}
	}
	src, err := volumes.Volume(from)
	if err != nil {
		return false, err
	}
	for dir := to; ; dir = filepath.Dir(dir) {
		dst, err := volumes.Volume(dir)
		if errors.Is(err, fs.ErrNotExist) && filepath.Dir(dir) != dir {
			continue
		}
		return !strings.EqualFold(src, dst) && err == nil, err
	}
}

func onboardMoveError(reason string, m OnboardMove) error {
	return fmt.Errorf("%s: %s → %s", reason, m.From, m.To)
}

var changedDuringMove = errors.New("changed_during_move")

type onboardRenameOutcome uint8

const (
	onboardNotRenamed onboardRenameOutcome = iota
	onboardRenamed
	onboardReverted
	onboardMisplaced
)

// Misplaced records the inode observed immediately after the rename and
// any different inode found during recovery. Nil means unavailable.
type onboardMisplacement struct {
	OnboardMove
	Expected   [2]uint64  `json:"expected"`
	Moved      *[2]uint64 `json:"moved,omitempty"`
	Observed   *[2]uint64 `json:"observed,omitempty"`
	ObservedAt string     `json:"observed_at,omitempty"`
}

type onboardRenameResult struct {
	outcome   onboardRenameOutcome
	misplaced *onboardMisplacement
}

func (e *Engine) renameOnboard(m OnboardMove, identity [2]uint64) (onboardRenameResult, error) {
	var override func(string, string) error
	var afterSnapshot func(string, string)
	if e.opt.OnboardFS != nil {
		if fs, ok := e.opt.OnboardFS.(interface{ Rename(string, string) error }); ok {
			override = fs.Rename
		}
		if fs, ok := e.opt.OnboardFS.(interface{ AfterRenameSnapshot(string, string) }); ok {
			afterSnapshot = fs.AfterRenameSnapshot
		}
	}
	outcome, err := pinnedOnboardRename(m.From, m.To, identity, override, afterSnapshot)
	return outcome, classifyOnboardMoveError(err, m)
}

func classifyOnboardMoveError(err error, m OnboardMove) error {
	if errors.Is(err, changedDuringMove) {
		return onboardMoveError(changedDuringMove.Error(), m)
	}
	if reason := onboardRenameReason(err); reason != "" {
		return onboardMoveError(reason, m)
	}
	return err
}
