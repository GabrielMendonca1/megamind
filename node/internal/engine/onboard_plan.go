package engine

import (
	"cmp"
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
	catalog    []byte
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
		paths[path] = onboardPathOrOriginal(path)
		return paths[path]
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

// The exported fields form the catalog snapshot checked on apply. Project's
// omitempty hides empty repo_keys, so also record their presence in order.
type onboardSnapshot struct {
	Companies   []onboardCompanyInput
	Owned       map[string]onboardOwnership
	ScanRoots   []string
	HasRepoKeys []bool

	account     string
	unavailable []string
	catalog     []byte
}

// Read all catalogs even for a filtered plan: a different company's catalog
// can disqualify a name match or turn a remote match into a conflict.
// Omit a server that does not answer only while another one does.
func (e *Engine) onboardInputs(ctx context.Context, slug string, dry bool) (*onboardSnapshot, error) {
	views := e.Companies()
	if slug != "" && !slices.ContainsFunc(views, func(v CompanyView) bool { return v.Slug == slug }) {
		return nil, ErrOnboardNotFound
	}
	e.mu.Lock()
	s := &onboardSnapshot{account: e.st.Active, ScanRoots: slices.Clone(e.st.ScanRoots), Owned: e.onboardOwnershipLocked()}
	e.mu.Unlock()
	answered := map[string]bool{}
	var unavailable []CompanyView
	var failure error
	for _, v := range views {
		catalog, err := e.projects(ctx, v.Slug, !dry)
		if err != nil {
			unavailable = append(unavailable, v)
			failure = fmt.Errorf("%s catalog: %w", v.Slug, err)
			continue
		}
		answered[v.Origin] = true
		sort.Slice(catalog, func(i, j int) bool { return catalog[i].ID < catalog[j].ID })
		// Stream state and sync diagnostics are not catalog changes.
		v.Stream = ""
		v.SyncError = ""
		s.Companies = append(s.Companies, onboardCompanyInput{v, catalog})
	}
	for _, v := range unavailable {
		if len(answered) == 0 || answered[v.Origin] {
			return nil, failure
		}
		s.unavailable = append(s.unavailable, v.Slug)
	}
	if dry {
		return s, nil // No apply, so no catalog comparison.
	}
	for _, c := range s.Companies {
		for _, p := range c.Catalog {
			s.HasRepoKeys = append(s.HasRepoKeys, p.RepoKeys != nil)
		}
	}
	var err error
	s.catalog, err = json.Marshal(s)
	return s, err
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
	return e.onboardPlanLocked(ctx, slug, false)
}

func (e *Engine) OnboardDryRun(ctx context.Context, slug string) (OnboardPlan, error) {
	e.op.Lock()
	defer e.op.Unlock()
	return e.onboardPlanLocked(ctx, slug, true)
}

func (e *Engine) onboardPlanLocked(ctx context.Context, slug string, dry bool) (OnboardPlan, error) {
	p := OnboardPlan{GeneratedAt: e.opt.Now().UTC(), Companies: []OnboardCompany{}}
	s, err := e.onboardInputs(ctx, slug, dry)
	if err != nil {
		return p, err
	}
	p.Unavailable = s.unavailable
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
	for _, f := range s.ScanRoots {
		addRoot(&roots, f)
	}
	for _, c := range s.Companies {
		for _, f := range c.View.Projects {
			addRoot(&mapped, f)
		}
		for _, f := range c.View.ScanRoots {
			addRoot(&roots, f)
		}
	}
	slices.Sort(mapped)
	slices.Sort(roots)
	roots = slices.Compact(roots)
	repos := map[string]localRepo{}
	if len(s.Companies) > 0 {
		repos, p.Partial = scanOnboard(ctx, fsys, e.opt.Now, home, mapped, roots)
	}
	if err := ctx.Err(); err != nil {
		return p, err
	}
	p.Companies = s.matchOnboard(home, roots, fsys, repos, slug)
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
		if r, ok := repos[onboardPathKey(path)]; ok && r.folder == path {
			stamps[path] = r.stamp
		} else {
			stamps[path], _, _ = readOnboardPath(fsys, path)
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
	e.onboard[p.ID] = &savedOnboardPlan{plan: approved, account: s.account, catalog: s.catalog, stamps: stamps, identities: identities}
	if !approved.Partial {
		e.rememberOnboardMissing(s.account, approved.Companies)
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
		} else if len(key) > 200 || !onboardRepoKey.MatchString(key) {
			continue
		}
		if key != "" && !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	return out
}

type onboardProject struct {
	slug     string
	view     ProjectView
	keys     []string
	hits     []matchCandidate
	conflict bool
}

type matchCandidate struct {
	folder, key, by string
	priority        int
	head            time.Time
}

func (a matchCandidate) compare(b matchCandidate) int {
	return cmp.Or(
		cmp.Compare(a.priority, b.priority),
		b.head.Compare(a.head),
		strings.Compare(a.folder, b.folder),
	)
}

// Keep the first matching remote per project, or the first catalog key
// with that basename when matching by name.
type projectHits map[*onboardProject]string

func (hits projectHits) add(p *onboardProject, key string) {
	if hits[p] == "" {
		hits[p] = key
	}
}

func (s *onboardSnapshot) matchOnboard(home string, roots []string, fsys OnboardFS, repos map[string]localRepo, filter string) []OnboardCompany {
	companies := make([]OnboardCompany, len(s.Companies))
	byCompany := map[string]*OnboardCompany{}
	var projects []*onboardProject
	byKey := map[string][]*onboardProject{}
	for i, in := range s.Companies {
		v := in.View
		v.BaseFolder = s.Owned[v.Slug].Base
		companies[i] = OnboardCompany{
			Slug: v.Slug, Name: v.Name, Base: onboardBase(fsys, home, v),
			Matched: []OnboardMatch{}, Missing: []OnboardMissing{}, Conflicts: []OnboardConflict{},
		}
		byCompany[v.Slug] = &companies[i]
		for _, view := range in.Catalog {
			view.Folder = s.Owned[v.Slug].Projects[view.ID]
			p := &onboardProject{slug: v.Slug, view: view, keys: projectKeys(view)}
			projects = append(projects, p)
			for _, key := range p.keys {
				byKey[key] = append(byKey[key], p)
			}
		}
	}
	register := func(repo localRepo, hits projectHits, by string) {
		folder := repo.folder
		slugs := map[string]bool{}
		for p := range hits {
			slugs[p.slug] = true
		}
		// A valid existing map stays put even if another catalog now includes it.
		// Report the conflict, but don't propose an action for that folder.
		if len(slugs) > 1 {
			var names []string
			for p := range hits {
				names = append(names, p.slug+"/"+p.view.ID)
			}
			slices.Sort(names)
			for slug := range slugs {
				c := byCompany[slug]
				c.Conflicts = append(c.Conflicts, OnboardConflict{folder, names})
			}
		}
		for p, key := range hits {
			hit := matchCandidate{folder: folder, key: key, by: by}
			if by == "remote" && samePath(p.view.Folder, folder) {
				hit.by = "already_mapped"
			} else if len(slugs) > 1 || ownedFolder(s.Owned, p.slug, folder) {
				p.conflict = true
				continue
			}
			if repo.stamp.head != nil {
				hit.head = repo.stamp.head.ModTime()
			}
			p.hits = append(p.hits, hit)
		}
	}
	var nameOnly []string
	for pathKey, repo := range repos {
		hits := projectHits{}
		for _, key := range repo.keys {
			for _, p := range byKey[key] {
				hits.add(p, key)
			}
		}
		if len(hits) == 0 {
			nameOnly = append(nameOnly, pathKey)
		} else {
			register(repo, hits, "remote")
		}
	}
	// Freeze eligibility before the name pass: all clones of the same
	// name are alternatives, even after the first one has matched.
	byName := map[string]projectHits{}
	for _, p := range projects {
		if len(p.hits) != 0 || p.conflict {
			continue
		}
		for _, key := range p.keys {
			name := filepath.Base(key)
			if byName[name] == nil {
				byName[name] = projectHits{}
			}
			byName[name].add(p, key)
		}
	}
	for _, pathKey := range nameOnly {
		repo := repos[pathKey]
		register(repo, byName[strings.ToLower(filepath.Base(repo.folder))], "name")
	}

	for _, p := range projects {
		c := byCompany[p.slug]
		if len(p.hits) == 0 {
			if !p.conflict {
				c.Missing = append(c.Missing, onboardMissing(p, c.Base))
			}
			continue
		}
		if len(p.hits) > 1 {
			// Prefer a mapped clone, then ordinary clones, then those in
			// another company's base. Compute containment only once per hit.
			for i, hit := range p.hits {
				if hit.by == "already_mapped" {
					p.hits[i].priority = -1
				} else if slices.ContainsFunc(companies, func(other OnboardCompany) bool {
					return other.Slug != p.slug && within(hit.folder, other.Base)
				}) {
					p.hits[i].priority = 1
				}
			}
			slices.SortFunc(p.hits, matchCandidate.compare)
		}
		best := p.hits[0]
		alt := make([]string, 0, len(p.hits)-1)
		for _, x := range p.hits[1:] {
			alt = append(alt, x.folder)
		}
		c.Matched = append(c.Matched, OnboardMatch{p.view.ID, p.view.Title, best.folder, best.key, best.by, alt})
	}
	out := []OnboardCompany{}
	for _, c := range companies {
		if filter == "" || filter == c.Slug {
			slices.SortFunc(c.Conflicts, func(a, b OnboardConflict) int { return strings.Compare(a.Folder, b.Folder) })
			c.Layout = layoutOnboard(c, home, roots, s.Owned, fsys)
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
	return onboardPathOrOriginal(filepath.Join(home, "Megamind", name))
}

func onboardMissing(p *onboardProject, base string) OnboardMissing {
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
		if m.By == "already_mapped" || overlapOnboardPath(m.Folder, c.Base) || ownedFolder(owned, c.Slug, m.Folder) {
			continue
		}
		container := onboardContainer(m.Folder, home, roots)
		rel, err := filepath.Rel(container, m.Folder)
		if err != nil || rel == "." {
			continue
		}
		move := OnboardMove{From: m.Folder, To: onboardPathOrOriginal(filepath.Join(c.Base, rel))}
		if !filepath.IsLocal(rel) || !insideOnboardBase(c.Base, move.To) {
			move.Movable = new(false)
			move.Reason = "outside_base"
		} else if ownedFolder(owned, c.Slug, move.To) {
			continue
		}
		proposed = append(proposed, move)
	}
	slices.SortFunc(proposed, func(a, b OnboardMove) int { return strings.Compare(a.From, b.From) })
	for _, m := range proposed {
		if slices.ContainsFunc(l.Moves, func(prev OnboardMove) bool {
			return within(m.From, prev.From) || overlapOnboardPath(m.To, prev.To)
		}) {
			continue
		}
		if cross, _ := onboardCrossVolume(fsys, m.From, m.To); m.Movable == nil && cross {
			m.Movable = new(false)
			m.Reason = crossVolume
		}
		l.Moves = append(l.Moves, m)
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
