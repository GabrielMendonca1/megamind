package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"megamind/node/internal/fsx"
)

type OnboardSelection struct {
	PlanID string            `json:"plan_id"`
	Accept []string          `json:"accept"`
	Layout map[string]string `json:"layout"`
	Clone  []string          `json:"clone"`
}
type OnboardResult struct {
	Applied []string         `json:"applied"`
	Moved   []OnboardMove    `json:"moved"`
	Cloned  []string         `json:"cloned"`
	Failed  []OnboardFailure `json:"failed"`
}
type OnboardFailure struct {
	ProjectID string `json:"project_id"`
	Error     string `json:"error"`
}

type onboardJournal struct {
	Account string         `json:"account"`
	Moves   []journalMove  `json:"moves"`
	Result  *OnboardResult `json:"result,omitempty"`
}
type journalMove struct {
	OnboardMove
	Slug string `json:"slug"`
	// A pre-rename intent can be recovered even if mm exits immediately after rename.
	Identity [2]uint64 `json:"identity"`
	Done     bool      `json:"done,omitempty"`
	Undone   bool      `json:"undone,omitempty"`
	NotMoved bool      `json:"not_moved,omitempty"`
	// Recovery paths are in the attempted direction, including for undo.
	Reverted  *OnboardMove         `json:"reverted,omitempty"`
	Misplaced *onboardMisplacement `json:"misplaced,omitempty"`
}

var onboardID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func (e *Engine) onboardJournalPath(id string) string {
	return filepath.Join(e.opt.Layout.State, "onboard", id+".json")
}
func (e *Engine) readOnboardJournal(id string) (onboardJournal, error) {
	var j onboardJournal
	if !onboardID.MatchString(id) {
		return j, ErrOnboardNotFound
	}
	data, err := os.ReadFile(e.onboardJournalPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return j, ErrOnboardNotFound
	}
	if err != nil {
		return j, err
	}
	return j, json.Unmarshal(data, &j)
}
func (e *Engine) writeOnboardJournal(id string, j *onboardJournal) error {
	path := e.onboardJournalPath(id)
	if err := fsx.ProtectDir(filepath.Dir(path)); err != nil {
		return err
	}
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return fsx.WriteFile(path, data)
}

// IDs normally stand alone. The qualified spelling is available when more
// than one company in a plan uses the same catalog ID.
func onboardSelections(p OnboardPlan, req OnboardSelection) (map[string]string, map[string]string, error) {
	resolve := func(items []string, match bool) (map[string]string, error) {
		byID := map[string][]string{}
		available := map[string]bool{}
		add := func(slug, id string) { key := slug + "/" + id; byID[id] = append(byID[id], key); available[key] = true }
		for _, c := range p.Companies {
			if match {
				for _, m := range c.Matched {
					add(c.Slug, m.ProjectID)
				}
			} else {
				for _, m := range c.Missing {
					add(c.Slug, m.ProjectID)
				}
			}
		}
		out := map[string]string{}
		for _, id := range items {
			key := id
			if !strings.Contains(id, "/") {
				if len(byID[id]) != 1 {
					return nil, fmt.Errorf("%w: %q is unknown or ambiguous", ErrOnboardRequest, id)
				}
				key = byID[id][0]
			}
			if !available[key] {
				return nil, fmt.Errorf("%w: %q is not in the plan", ErrOnboardRequest, id)
			}
			if _, ok := out[key]; !ok {
				out[key] = id
			}
		}
		return out, nil
	}
	for slug, choice := range req.Layout {
		if !slices.ContainsFunc(p.Companies, func(c OnboardCompany) bool { return c.Slug == slug && slices.Contains(c.Layout.Choices, choice) }) {
			return nil, nil, fmt.Errorf("%w: %q layout for %q", ErrOnboardRequest, choice, slug)
		}
	}
	accept, err := resolve(req.Accept, true)
	if err != nil {
		return nil, nil, err
	}
	clone, err := resolve(req.Clone, false)
	return accept, clone, err
}

func (e *Engine) OnboardApply(ctx context.Context, req OnboardSelection) (OnboardResult, error) {
	e.op.Lock()
	defer e.op.Unlock()
	out := OnboardResult{Applied: []string{}, Moved: []OnboardMove{}, Cloned: []string{}, Failed: []OnboardFailure{}}
	e.mu.Lock()
	account := e.st.Active
	e.mu.Unlock()
	if j, err := e.readOnboardJournal(req.PlanID); err == nil {
		if j.Account != account {
			return out, ErrOnboardNotFound
		}
		if j.Result == nil {
			return out, ErrOnboardStale
		}
		return *j.Result, nil
	} else if !errors.Is(err, ErrOnboardNotFound) {
		return out, err
	}
	saved := e.onboard[req.PlanID]
	if saved == nil || saved.account != account {
		return out, ErrOnboardNotFound
	}
	accept, clones, err := onboardSelections(saved.plan, req)
	if err != nil {
		return out, err
	}
	current, _, owned, catalog, _, err := e.onboardInputs(ctx, false)
	if err != nil {
		return out, err
	}
	if current != saved.account || catalog != saved.catalog {
		return out, ErrOnboardStale
	}
	for path, before := range saved.stamps {
		now, _ := readOnboardPath(e.onboardFS(), path)
		if !before.equal(now.stamp) {
			return out, ErrOnboardStale
		}
		if err := onboardPathSafe(filepath.Dir(path)); err != nil {
			return out, ErrOnboardStale
		}
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	j := onboardJournal{Account: account, Moves: []journalMove{}}
	if err := e.writeOnboardJournal(req.PlanID, &j); err != nil {
		return out, err
	}
	fail := func(id string, err error) { out.Failed = append(out.Failed, OnboardFailure{id, err.Error()}) }
	for _, c := range saved.plan.Companies {
		moved := []OnboardMove{}
		rejected := map[string]error{}
		if req.Layout[c.Slug] == "organize" {
			for _, m := range c.Layout.Moves {
				// Only selecting the listed source project authorizes this pair. A
				// descendant's selection alone does not authorize moving its container.
				if !slices.ContainsFunc(c.Matched, func(p OnboardMatch) bool { return samePath(p.Folder, m.From) && accept[c.Slug+"/"+p.ProjectID] != "" }) {
					continue
				}
				if m.Movable != nil && !*m.Movable {
					rejected[m.From] = onboardMoveError(m.Reason, m)
					continue
				}
				if err := ctx.Err(); err != nil {
					rejected[m.From] = err
					continue
				}
				err := e.journalRename(req.PlanID, &j, c.Slug, c.Base, m, saved.identities[m.From], owned)
				if err != nil {
					rejected[m.From] = classifyOnboardMoveError(err, m)
					continue
				}
				moved = append(moved, m)
				out.Moved = append(out.Moved, m)
			}
		}
		for _, m := range c.Matched {
			id := accept[c.Slug+"/"+m.ProjectID]
			if id == "" || m.By == "already_mapped" {
				continue
			}
			var err error
			for path, cause := range rejected {
				if within(m.Folder, path) {
					err = cause
					break
				}
			}
			if err == nil {
				folder := rebaseOnboardPath(m.Folder, moved)
				if err = onboardPathSafe(folder); err == nil {
					_, err = e.mapProjectLocked(c.Slug, m.ProjectID, folder)
				}
			}
			if err != nil {
				fail(id, err)
			} else {
				out.Applied = append(out.Applied, id)
			}
		}
		for _, m := range c.Missing {
			id := clones[c.Slug+"/"+m.ProjectID]
			if id == "" {
				continue
			}
			if err := e.cloneOnboard(ctx, c.Slug, m, owned); err != nil {
				fail(id, err)
				continue
			}
			out.Cloned = append(out.Cloned, id)
			if _, err := e.mapProjectLocked(c.Slug, m.ProjectID, m.Target); err != nil {
				fail(id, err)
			} else {
				out.Applied = append(out.Applied, id)
			}
		}
	}
	j.Result = &out
	return out, e.writeOnboardJournal(req.PlanID, &j)
}

func rebaseOnboardPath(folder string, moves []OnboardMove) string {
	for _, m := range moves {
		if within(folder, m.From) {
			if rel, err := filepath.Rel(m.From, folder); err == nil {
				return filepath.Join(m.To, rel)
			}
		}
	}
	return folder
}

// Inspect the closest existing ancestor of a canonical plan path. A
// symlink/reparse-point introduced after the plan must not redirect a write.
func onboardPathSafe(path string) error {
	if !NativeFolder(path) {
		return errors.New("not a local path")
	}
	for dir := path; ; dir = filepath.Dir(dir) {
		fi, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) && filepath.Dir(dir) != dir {
			continue
		}
		if err != nil {
			return err
		}
		real, err := filepath.EvalSymlinks(dir)
		if err != nil || !fi.IsDir() || !samePath(real, dir) {
			return errors.New("unsafe or redirected onboarding path")
		}
		return nil
	}
}

func prepareOnboardTarget(path string) error {
	if err := onboardPathSafe(path); err != nil {
		return err
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return errors.New("onboarding destination already exists or is unavailable")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return onboardPathSafe(filepath.Dir(path))
}

func (e *Engine) journalRename(id string, j *onboardJournal, slug, base string, m OnboardMove, identity [2]uint64, owned map[string]onboardOwnership) error {
	e.agentPaths.Lock()
	defer e.agentPaths.Unlock()
	if !insideOnboardBase(base, m.To) {
		return onboardMoveError("outside_base", m)
	}
	target, err := canonicalOnboardPath(m.To)
	if err != nil {
		return onboardMoveError(changedDuringMove.Error(), m)
	}
	if !insideOnboardBase(base, target) {
		return onboardMoveError("outside_base", m)
	}
	if target != m.To {
		return onboardMoveError(changedDuringMove.Error(), m)
	}
	if identity == ([2]uint64{}) {
		return onboardMoveError(changedDuringMove.Error(), m)
	}
	if ownedFolder(owned, slug, m.From) || ownedFolder(owned, slug, m.To) {
		return errors.New("folder belongs to another company")
	}
	for _, folder := range owned[slug].Projects {
		if within(folder, m.From) {
			return errors.New("move would relocate an existing project mapping")
		}
	}
	if within(owned[slug].Base, m.From) {
		return errors.New("move would relocate the company base")
	}
	if err := e.onboardMoveAllowed(m.From); err != nil {
		return err
	}
	if err := onboardPathSafe(m.From); err != nil {
		return onboardMoveError(changedDuringMove.Error(), m)
	}
	cross, err := onboardCrossVolume(e.onboardFS(), m.From, m.To)
	if cross {
		return onboardMoveError(crossVolume, m)
	}
	if err != nil {
		return err
	}
	if err := prepareOnboardTarget(m.To); err != nil {
		return err
	}
	j.Moves = append(j.Moves, journalMove{OnboardMove: m, Slug: slug, Identity: identity})
	if err := e.writeOnboardJournal(id, j); err != nil {
		j.Moves = j.Moves[:len(j.Moves)-1]
		return err
	}
	if outcome, err := e.renameOnboard(m, identity); err != nil {
		entry := &j.Moves[len(j.Moves)-1]
		switch outcome.outcome {
		case onboardReverted:
			entry.NotMoved = true
			entry.Reverted = &m
		case onboardMisplaced:
			entry.Misplaced = outcome.misplaced
		case onboardNotRenamed:
			j.Moves = j.Moves[:len(j.Moves)-1]
		case onboardRenamed:
			// Retain the intent without marking the move complete.
			return err
		}
		return errors.Join(err, e.writeOnboardJournal(id, j))
	}
	j.Moves[len(j.Moves)-1].Done = true
	return e.writeOnboardJournal(id, j)
}

func (e *Engine) onboardMoveAllowed(folder string) error {
	h := Headless{Layout: e.opt.Layout}
	entries, err := os.ReadDir(h.hosts())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".lock")
		if !ok || !validCommandID(id) {
			continue
		}
		lock, err := fsx.TryLock(h.hostLock(id))
		if err == nil {
			_ = lock.Unlock()
			continue
		}
		if !errors.Is(err, fsx.ErrLocked) {
			return err
		}
		host, err := h.readHost(id)
		if err != nil || !NativeFolder(host.Cwd) {
			return errors.New("cannot verify the working directory of a running Agent")
		}
		if within(host.Cwd, folder) {
			return errors.New("folder contains the working directory of a running Agent")
		}
	}
	return nil
}

// OnboardUndo reverts completed renames in reverse order. Clone and keep
// operations are not undone. If restoration is blocked it can be retried.
func (e *Engine) OnboardUndo(id string) ([]OnboardMove, error) {
	e.op.Lock()
	defer e.op.Unlock()
	e.agentPaths.Lock()
	defer e.agentPaths.Unlock()
	restored := []OnboardMove{}
	j, err := e.readOnboardJournal(id)
	if err != nil {
		return restored, err
	}
	e.mu.Lock()
	account := e.st.Active
	a := e.st.Accounts[account]
	e.mu.Unlock()
	if j.Account != account {
		return restored, ErrOnboardNotFound
	}
	for i := len(j.Moves) - 1; i >= 0; i-- {
		m := &j.Moves[i]
		if m.Misplaced != nil {
			// Never operate on an unidentified entry left by a failed recovery.
			return restored, onboardMoveError(changedDuringMove.Error(), m.Misplaced.OnboardMove)
		}
		if m.Undone || m.NotMoved {
			continue
		}
		if err := e.onboardMoveAllowed(m.To); err != nil {
			return restored, err
		}
		e.mu.Lock()
		owned := e.onboardOwnershipLocked()
		foreign := ownedFolder(owned, m.Slug, m.To) || ownedFolder(owned, m.Slug, m.From)
		projects := map[string]string{}
		if a != nil && a.Prefs[m.Slug] != nil {
			for project, folder := range owned[m.Slug].Projects {
				if within(folder, m.To) {
					projects[project] = folder
				}
			}
			foreign = foreign || within(owned[m.Slug].Base, m.To)
		}
		e.mu.Unlock()
		if foreign {
			return restored, errors.New("undo would relocate another mapping or a company base")
		}
		if identity, err := onboardIdentity(m.To); err == nil {
			if identity != m.Identity {
				return restored, onboardMoveError(changedDuringMove.Error(), OnboardMove{From: m.To, To: m.From})
			}
			if err := onboardPathSafe(m.To); err != nil {
				return restored, err
			}
			if err := prepareOnboardTarget(m.From); err != nil {
				return restored, err
			}
			reverse := OnboardMove{From: m.To, To: m.From}
			if outcome, err := e.renameOnboard(reverse, m.Identity); err != nil {
				switch outcome.outcome {
				case onboardReverted:
					m.Reverted = &reverse
				case onboardMisplaced:
					m.Misplaced = outcome.misplaced
				default:
					return restored, err
				}
				return restored, errors.Join(err, e.writeOnboardJournal(id, &j))
			}
			restored = append(restored, reverse)
		} else if !errors.Is(err, os.ErrNotExist) {
			return restored, err
		} else if identity, err := onboardIdentity(m.From); err != nil || identity != m.Identity {
			return restored, onboardMoveError(changedDuringMove.Error(), OnboardMove{From: m.To, To: m.From})
		}
		for project, folder := range projects {
			before := rebaseOnboardPath(folder, []OnboardMove{{From: m.To, To: m.From}})
			if _, err := e.mapProjectLocked(m.Slug, project, before); err != nil {
				return restored, err
			}
		}
		m.Undone = true
		if err := e.writeOnboardJournal(id, &j); err != nil {
			return restored, err
		}
	}
	return restored, nil
}
