package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

var (
	ErrOnboardNotFound = errors.New("onboarding plan or company not found")
	ErrOnboardStale    = errors.New("onboarding plan is stale; generate a new plan")
	ErrOnboardRequest  = errors.New("invalid onboarding selection")
)

type OnboardPlan struct {
	ID          string    `json:"plan_id"`
	GeneratedAt time.Time `json:"generated_at"`
	Partial     bool      `json:"partial"`
	// Unavailable are the companies left out because their server does not
	// answer, while another one does.
	Unavailable []string         `json:"unavailable,omitempty"`
	Companies   []OnboardCompany `json:"companies"`
}
type OnboardCompany struct {
	Slug      string            `json:"slug"`
	Name      string            `json:"name"`
	Base      string            `json:"base"`
	Matched   []OnboardMatch    `json:"matched"`
	Layout    OnboardLayout     `json:"layout"`
	Missing   []OnboardMissing  `json:"missing"`
	Conflicts []OnboardConflict `json:"conflicts"`
}
type OnboardMatch struct {
	ProjectID    string   `json:"project_id"`
	Title        string   `json:"title"`
	Folder       string   `json:"folder"`
	RepoKey      string   `json:"repo_key"`
	By           string   `json:"by"`
	Alternatives []string `json:"alternatives"`
}
type OnboardLayout struct {
	Spread         bool          `json:"spread"`
	Parents        []string      `json:"parents"`
	Choices        []string      `json:"choices"`
	OrganizeTarget string        `json:"organize_target"`
	Moves          []OnboardMove `json:"moves"`
}
type OnboardMove struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Movable *bool  `json:"movable,omitempty"`
	Reason  string `json:"reason,omitempty"`
}
type OnboardMissing struct {
	ProjectID string `json:"project_id"`
	Title     string `json:"title"`
	CloneURL  string `json:"clone_url"`
	Target    string `json:"target"`
}
type OnboardConflict struct {
	Folder   string   `json:"folder"`
	Projects []string `json:"projects"`
}

type savedOnboardPlan struct {
	plan       OnboardPlan
	account    string
	catalog    string
	stamps     map[string]diskStamp
	identities map[string][2]uint64
}
type onboardCompanyInput struct {
	View    CompanyView
	Catalog []ProjectView
}
type onboardOwnership struct {
	Base     string
	Projects map[string]string
}

// Include inactive and signed-out accounts, without fetching their catalogs.
// Only the active account's keys can compare equal to a company slug.
func (e *Engine) onboardOwnershipLocked() map[string]onboardOwnership {
	out := map[string]onboardOwnership{}
	paths := map[string]string{}
	canonical := func(path string) string {
		if p, ok := paths[path]; ok {
			return p
		}
		p, err := canonicalOnboardPath(path)
		if err != nil {
			p = path
		}
		paths[path] = p
		return p
	}
	for account, a := range e.st.Accounts {
		for slug, p := range a.Prefs {
			key := slug
			if account != e.st.Active {
				key = account + "/" + slug
			}
			snapshot := onboardOwnership{Base: canonical(p.BaseFolder), Projects: map[string]string{}}
			for id, path := range p.Projects {
				snapshot.Projects[id] = canonical(path)
			}
			out[key] = snapshot
		}
	}
	return out
}

// Read all catalogs even for a filtered plan: a different company's catalog
// can disqualify a name match or turn a remote match into a conflict.
// The companies of a server that does not answer are left out while another
// server's are read; they are the last result but one.
func (e *Engine) onboardInputs(ctx context.Context, dry bool) (string, []onboardCompanyInput, map[string]onboardOwnership, string, []string, error) {
	e.mu.Lock()
	account := e.st.Active
	scanRoots := slices.Clone(e.st.ScanRoots)
	owned := e.onboardOwnershipLocked()
	e.mu.Unlock()
	companies := []onboardCompanyInput{}
	answered, unavailable := map[string]bool{}, []CompanyView{}
	var failure error
	for _, v := range e.Companies() {
		catalog, err := e.projects(ctx, v.Slug, !dry)
		if err != nil {
			unavailable, failure = append(unavailable, v), fmt.Errorf("%s catalog: %w", v.Slug, err)
			continue
		}
		answered[v.Origin] = true
		sort.Slice(catalog, func(i, j int) bool { return catalog[i].ID < catalog[j].ID })
		// Stream state and sync diagnostics are not catalog changes.
		v.Stream = ""
		v.SyncError = ""
		companies = append(companies, onboardCompanyInput{v, catalog})
	}
	var left []string
	for _, v := range unavailable {
		if len(answered) == 0 || answered[v.Origin] {
			return "", nil, nil, "", nil, failure
		}
		left = append(left, v.Slug)
	}
	// Preserve the distinction between an absent repo_keys and an explicit
	// empty list, even though Project's view uses omitempty.
	keys := make([][][]string, len(companies))
	for i, c := range companies {
		for _, p := range c.Catalog {
			keys[i] = append(keys[i], p.RepoKeys)
		}
	}
	raw, err := json.Marshal([]any{companies, owned, keys, scanRoots})
	return account, companies, owned, string(raw), left, err
}

func (e *Engine) onboardFS() OnboardFS {
	if e.opt.OnboardFS != nil {
		return e.opt.OnboardFS
	}
	return onboardOS{}
}

func (e *Engine) OnboardPlan(ctx context.Context, slug string) (OnboardPlan, error) {
	e.op.Lock()
	defer e.op.Unlock()
	return e.onboardPlanLocked(ctx, slug)
}

func (e *Engine) OnboardDryRun(ctx context.Context, slug string) (OnboardPlan, error) {
	e.op.Lock()
	defer e.op.Unlock()
	return e.buildOnboardPlanLocked(ctx, slug, true)
}

func (e *Engine) onboardPlanLocked(ctx context.Context, slug string) (OnboardPlan, error) {
	return e.buildOnboardPlanLocked(ctx, slug, false)
}

func (e *Engine) buildOnboardPlanLocked(ctx context.Context, slug string, dry bool) (OnboardPlan, error) {
	p := OnboardPlan{GeneratedAt: e.opt.Now().UTC(), Companies: []OnboardCompany{}}
	if slug != "" && !slices.ContainsFunc(e.Companies(), func(v CompanyView) bool { return v.Slug == slug }) {
		return p, ErrOnboardNotFound
	}
	account, companies, owned, catalog, unavailable, err := e.onboardInputs(ctx, dry)
	if err != nil {
		return p, err
	}
	p.Unavailable = unavailable
	home := e.opt.OnboardHome
	if home == "" {
		home, err = os.UserHomeDir()
		if err != nil {
			return p, err
		}
	}
	home, err = CanonicalFolder(home)
	if err != nil {
		return p, err
	}
	fsys := e.onboardFS()
	var mapped, roots []string
	addRoot := func(target *[]string, folder string) {
		if f, err := CanonicalFolder(folder); err == nil {
			*target = append(*target, f)
		}
	}
	for _, f := range e.OnboardScanRoots() {
		addRoot(&roots, f)
	}
	for i := range companies {
		c := &companies[i]
		c.View.BaseFolder = owned[c.View.Slug].Base
		for _, f := range c.View.Projects {
			addRoot(&mapped, f)
		}
		for _, f := range c.View.ScanRoots {
			addRoot(&roots, f)
		}
		for i, p := range c.Catalog {
			c.Catalog[i].Folder = owned[c.View.Slug].Projects[p.ID]
		}
	}
	slices.Sort(mapped)
	slices.Sort(roots)
	roots = slices.Compact(roots)
	repos := map[string]localRepo{}
	if len(companies) > 0 {
		repos, p.Partial = scanOnboard(ctx, fsys, e.opt.Now, home, mapped, roots)
	}
	if err := ctx.Err(); err != nil {
		return p, err
	}
	p.Companies = matchOnboard(companies, owned, home, roots, fsys, repos, slug)
	p.ID = randomHex(16)
	if dry {
		return p, nil
	}
	stamps := map[string]diskStamp{}
	identities := map[string][2]uint64{}
	stamp := func(path string) {
		if path == "" {
			return
		}
		if r, ok := repos[path]; ok {
			stamps[path] = r.stamp
		} else {
			r, _ := readOnboardPath(fsys, path)
			stamps[path] = r.stamp
		}
	}
	for _, c := range p.Companies {
		for _, m := range c.Matched {
			stamp(m.Folder)
			for _, a := range m.Alternatives {
				stamp(a)
			}
		}
		for _, m := range c.Missing {
			stamp(m.Target)
		}
		for _, m := range c.Layout.Moves {
			if m.Movable != nil && !*m.Movable {
				continue
			}
			stamp(m.From)
			stamp(m.To)
			id, err := onboardIdentity(m.From)
			info, _ := os.Lstat(m.From)
			if err == nil && sameDiskInfo(info, stamps[m.From].info) {
				identities[m.From] = id
			}
		}
	}
	if e.onboard == nil {
		e.onboard = map[string]*savedOnboardPlan{}
	}
	// Bound outstanding plans; a journal (and undo) is independent of this cache.
	if len(e.onboard) >= 64 {
		oldest := ""
		for id, s := range e.onboard {
			if oldest == "" || s.plan.GeneratedAt.Before(e.onboard[oldest].plan.GeneratedAt) {
				oldest = id
			}
		}
		delete(e.onboard, oldest)
	}
	// The returned plan is mutable by in-process clients; don't share its slices.
	var approved OnboardPlan
	data, _ := json.Marshal(p)
	if err := json.Unmarshal(data, &approved); err != nil {
		return p, err
	}
	e.onboard[p.ID] = &savedOnboardPlan{plan: approved, account: account, catalog: catalog, stamps: stamps, identities: identities}
	if !approved.Partial {
		e.rememberOnboardMissing(account, approved.Companies)
	}
	return p, nil
}

func projectKeys(p ProjectView) []string {
	var out []string
	raw := p.RepoKeys
	if raw == nil {
		raw = p.Repos
	}
	for _, key := range raw {
		if p.RepoKeys == nil {
			key = normalizeRepoKey(key)
		}
		if len(key) <= 200 && onboardRepoKey.MatchString(key) && !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	return out
}

type onboardProject struct {
	slug string
	view ProjectView
	keys []string
}

type matchCandidate struct {
	repo    localRepo
	key, by string
}

func matchOnboard(input []onboardCompanyInput, owned map[string]onboardOwnership, home string, roots []string, fsys OnboardFS, repos map[string]localRepo, filter string) []OnboardCompany {
	companies := []OnboardCompany{}
	byCompany := map[string]int{}
	var projects []onboardProject
	byKey, byName := map[string][]int{}, map[string][]int{}
	for _, in := range input {
		v := in.View
		base := onboardBase(fsys, home, v)
		byCompany[v.Slug] = len(companies)
		companies = append(companies, OnboardCompany{Slug: v.Slug, Name: v.Name, Base: base, Matched: []OnboardMatch{}, Missing: []OnboardMissing{}, Conflicts: []OnboardConflict{}})
		for _, p := range in.Catalog {
			i := len(projects)
			keys := projectKeys(p)
			projects = append(projects, onboardProject{v.Slug, p, keys})
			for _, k := range keys {
				byKey[k] = append(byKey[k], i)
				name := filepath.Base(k)
				byName[name] = append(byName[name], i)
			}
		}
	}
	paths := make([]string, 0, len(repos))
	for folder := range repos {
		paths = append(paths, folder)
	}
	slices.Sort(paths)
	candidates := make([][]matchCandidate, len(projects))
	conflicts := map[int]bool{}
	register := func(folder string, hits map[int]matchCandidate) {
		slugs := map[string]bool{}
		names := []string{}
		for i := range hits {
			p := projects[i]
			slugs[p.slug] = true
			names = append(names, p.slug+"/"+p.view.ID)
		}
		// A valid existing map stays put even if another catalog now includes it.
		// Report the conflict, but don't propose an action for that folder.
		if len(slugs) > 1 {
			slices.Sort(names)
			for slug := range slugs {
				c := &companies[byCompany[slug]]
				c.Conflicts = append(c.Conflicts, OnboardConflict{folder, names})
			}
		}
		for i, hit := range hits {
			if (len(slugs) > 1 || ownedFolder(owned, projects[i].slug, folder)) && hit.by != "already_mapped" {
				conflicts[i] = true
				continue
			}
			candidates[i] = append(candidates[i], hit)
		}
	}
	var nameOnly []string
	for _, folder := range paths {
		repo := repos[folder]
		hits := map[int]matchCandidate{}
		for _, key := range repo.keys {
			for _, i := range byKey[key] {
				if _, ok := hits[i]; ok {
					continue
				}
				by := "remote"
				if samePath(projects[i].view.Folder, folder) {
					by = "already_mapped"
				}
				hits[i] = matchCandidate{repo, key, by}
			}
		}
		if len(hits) == 0 {
			nameOnly = append(nameOnly, folder)
		} else {
			register(folder, hits)
		}
	}
	needsName := make([]bool, len(projects))
	for i := range projects {
		needsName[i] = len(candidates[i]) == 0 && !conflicts[i]
	}
	for _, folder := range nameOnly {
		repo := repos[folder]
		hits := map[int]matchCandidate{}
		name := strings.ToLower(filepath.Base(folder))
		for _, i := range byName[name] {
			if !needsName[i] {
				continue
			}
			for _, k := range projects[i].keys {
				if filepath.Base(k) == name {
					hits[i] = matchCandidate{repo, k, "name"}
					break
				}
			}
		}
		register(folder, hits)
	}

	for i, p := range projects {
		c := &companies[byCompany[p.slug]]
		hits := candidates[i]
		if len(hits) == 0 {
			if !conflicts[i] {
				c.Missing = append(c.Missing, onboardMissing(p, c.Base))
			}
			continue
		}
		foreignBase := func(folder string) bool {
			for _, other := range companies {
				if other.Slug != p.slug && within(folder, other.Base) {
					return true
				}
			}
			return false
		}
		slices.SortFunc(hits, func(a, b matchCandidate) int {
			rank := func(c matchCandidate) int {
				switch c.by {
				case "already_mapped":
					return 0
				case "remote":
					return 1
				default:
					return 2
				}
			}
			if d := rank(a) - rank(b); d != 0 {
				return d
			}
			if foreignBase(a.repo.folder) != foreignBase(b.repo.folder) {
				if foreignBase(a.repo.folder) {
					return 1
				}
				return -1
			}
			mt := func(c matchCandidate) time.Time {
				if c.repo.stamp.head != nil {
					return c.repo.stamp.head.ModTime()
				}
				return time.Time{}
			}
			if d := mt(b).Compare(mt(a)); d != 0 {
				return d
			}
			return strings.Compare(a.repo.folder, b.repo.folder)
		})
		best := hits[0]
		alt := []string{}
		for _, x := range hits[1:] {
			if x.by == best.by || (best.by == "already_mapped" && x.by == "remote") {
				alt = append(alt, x.repo.folder)
			}
		}
		c.Matched = append(c.Matched, OnboardMatch{p.view.ID, p.view.Title, best.repo.folder, best.key, best.by, alt})
	}
	out := []OnboardCompany{}
	for _, c := range companies {
		if filter == "" || filter == c.Slug {
			slices.SortFunc(c.Conflicts, func(a, b OnboardConflict) int { return strings.Compare(a.Folder, b.Folder) })
			c.Layout = layoutOnboard(c, home, roots, owned, fsys)
			out = append(out, c)
		}
	}
	return out
}

func ownedFolder(owned map[string]onboardOwnership, slug, path string) bool {
	for other, p := range owned {
		if other == slug {
			continue
		}
		if overlapOnboardPath(path, p.Base) {
			return true
		}
		for _, folder := range p.Projects {
			if overlapOnboardPath(path, folder) {
				return true
			}
		}
	}
	return false
}

func onboardBase(fsys OnboardFS, home string, v CompanyView) string {
	if NativeFolder(v.BaseFolder) {
		return filepath.Clean(v.BaseFolder)
	}
	name := strings.TrimSpace(v.Name)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\:*?"<>|`) {
		name = v.Slug
	}
	for _, n := range []string{name, v.Slug, strings.ToUpper(v.Slug)} {
		path := filepath.Join(home, n)
		if fi, err := fsys.Lstat(path); err == nil && fi.IsDir() {
			if p, err := canonicalOnboardPath(path); err == nil {
				return p
			}
		}
	}
	path := filepath.Join(home, "Megamind", name)
	if p, err := canonicalOnboardPath(path); err == nil {
		return p
	}
	return path
}

func onboardMissing(p onboardProject, base string) OnboardMissing {
	m := OnboardMissing{ProjectID: p.view.ID, Title: p.view.Title}
	for _, repo := range p.view.Repos {
		if name := githubCloneName(repo); name != "" {
			m.CloneURL = repo
			m.Target = filepath.Join(base, name)
			return m
		}
	}
	for _, key := range p.keys {
		if !strings.HasPrefix(key, "github.com/") {
			continue
		}
		url := "https://" + key + ".git"
		if name := githubCloneName(url); name != "" {
			m.CloneURL = url
			m.Target = filepath.Join(base, name)
			return m
		}
	}
	return m
}

func layoutOnboard(c OnboardCompany, home string, roots []string, owned map[string]onboardOwnership, fsys OnboardFS) OnboardLayout {
	l := OnboardLayout{OrganizeTarget: c.Base, Choices: []string{"keep"}, Parents: []string{}, Moves: []OnboardMove{}}
	for _, m := range c.Matched {
		l.Parents = append(l.Parents, filepath.Dir(m.Folder))
	}
	slices.SortFunc(l.Parents, func(a, b string) int { return strings.Compare(onboardPathKey(a), onboardPathKey(b)) })
	l.Parents = slices.CompactFunc(l.Parents, func(a, b string) bool { return onboardPathKey(a) == onboardPathKey(b) })
	if len(l.Parents) == 0 {
		return l
	}
	common := l.Parents[0]
	for _, p := range l.Parents[1:] {
		for !within(p, common) {
			parent := filepath.Dir(common)
			if parent == common {
				common = ""
				break
			}
			common = parent
		}
		if common == "" {
			break
		}
	}
	l.Spread = !within(common, home) || samePath(common, home)
	if !l.Spread {
		return l
	}
	var proposed []OnboardMove
	for _, m := range c.Matched {
		if m.By == "already_mapped" || within(m.Folder, c.Base) || within(c.Base, m.Folder) || ownedFolder(owned, c.Slug, m.Folder) {
			continue
		}
		container := onboardContainer(m.Folder, home, roots)
		rel, err := filepath.Rel(container, m.Folder)
		if err != nil || rel == "." {
			continue
		}
		to := filepath.Join(c.Base, rel)
		move := OnboardMove{From: m.Folder, To: to}
		if resolved, err := canonicalOnboardPath(to); err == nil {
			move.To = resolved
		}
		if !filepath.IsLocal(rel) || !insideOnboardBase(c.Base, move.To) {
			blocked := false
			move.Movable = &blocked
			move.Reason = "outside_base"
		}
		if move.Movable == nil && ownedFolder(owned, c.Slug, move.To) {
			continue
		}
		proposed = append(proposed, move)
	}
	slices.SortFunc(proposed, func(a, b OnboardMove) int { return strings.Compare(a.From, b.From) })
	for _, m := range proposed {
		collision := false
		for _, prev := range l.Moves {
			if within(m.From, prev.From) || within(m.To, prev.To) || within(prev.To, m.To) {
				collision = true
				break
			}
		}
		if !collision {
			if cross, _ := onboardCrossVolume(fsys, m.From, m.To); m.Movable == nil && cross {
				movable := false
				m.Movable = &movable
				m.Reason = crossVolume
			}
			l.Moves = append(l.Moves, m)
		}
	}
	if len(l.Moves) > 0 {
		l.Choices = append(l.Choices, "organize")
	}
	return l
}

func onboardContainer(folder, home string, roots []string) string {
	// For ~/code/client/repo, code is the container, and client/repo is
	// intentional hierarchy. A configured root is a more explicit container.
	best := ""
	for _, root := range roots {
		if !samePath(root, folder) && within(folder, root) && len(root) > len(best) {
			best = root
		}
	}
	if best != "" {
		return best
	}
	if rel, err := filepath.Rel(home, folder); err == nil && within(folder, home) {
		if first, _, nested := strings.Cut(rel, string(filepath.Separator)); nested {
			return filepath.Join(home, first)
		}
	}
	return filepath.Dir(folder)
}
