//go:build !darwin && !windows && !(linux && (amd64 || arm64))

package engine

import "errors"

func onboardRename(from, to string) error {
	return errors.New("safe onboarding rename is not supported on this platform")
}

func pinnedOnboardRename(from, to string, _ [2]uint64, _ func(string, string) error, _ func(string, string)) (onboardRenameResult, error) {
	return onboardRenameResult{outcome: onboardNotRenamed}, onboardRename(from, to)
}
