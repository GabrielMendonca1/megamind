package engine

import (
	"fmt"
	"slices"
)

// OnboardScanRoots returns the additional roots for all companies on this device.
func (e *Engine) OnboardScanRoots() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string{}, e.st.ScanRoots...)
}

// SetOnboardScanRoots replaces the device-wide extra scan roots.
func (e *Engine) SetOnboardScanRoots(roots []string) ([]string, error) {
	canonical := []string{}
	for _, root := range roots {
		path, err := CanonicalFolder(root)
		if err != nil {
			return nil, fmt.Errorf("%w: scan root %q: %v", ErrOnboardRequest, root, err)
		}
		if !slices.ContainsFunc(canonical, func(other string) bool { return samePath(path, other) }) {
			canonical = append(canonical, path)
		}
	}
	e.op.Lock()
	defer e.op.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	old := e.st.ScanRoots
	e.st.ScanRoots = canonical
	if err := saveState(e.opt.Layout.StateFile(), e.st); err != nil {
		e.st.ScanRoots = old
		return nil, err
	}
	return append([]string{}, canonical...), nil
}
