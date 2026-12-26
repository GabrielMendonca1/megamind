package engine

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"megamind/node/internal/remote"
)

func contextText(text string) ContextText {
	return ContextText{Hash: fmt.Sprintf("%x", sha256.Sum256([]byte(text))), Text: text}
}
func clipChars(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}
func oneLine(s string, n int) string { return clipChars(strings.Join(strings.Fields(s), " "), n) }

type sessionCompanyMap struct {
	slug    string
	name    string
	folders map[string]string
}
type sessionCompanyKey struct{ account, slug, url string }
type sessionCompanyBlock struct {
	catalog []remote.Project
	ops     remote.OpsView
}

func (e *Engine) sessionRouting(cwd string) (account, company, project string, snapshot []sessionCompanyMap) {
	e.mu.Lock()
	defer e.mu.Unlock()
	account = e.st.Active
	a := e.st.Accounts[account]
	if a == nil || !a.SignedIn {
		return
	}
	for _, c := range a.Companies {
		m := sessionCompanyMap{slug: c.Slug, name: c.DisplayName(), folders: map[string]string{}}
		if p := a.Prefs[c.Slug]; p != nil {
			for id, folder := range p.Projects {
				m.folders[id] = folder
			}
		}
		snapshot = append(snapshot, m)
	}
	sort.Slice(snapshot, func(i, j int) bool { return snapshot[i].slug < snapshot[j].slug })
	if c, p, ok := e.teamFolder(account, cwd); ok {
		return account, c, p, snapshot
	}
	best := ""
	for _, m := range snapshot {
		for _, id := range sortedKeys(m.folders) {
			folder := m.folders[id]
			if len(folder) > len(best) && pathWithin(folder, cwd) {
				best, company, project = folder, m.slug, id
			}
		}
	}
	return
}
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (e *Engine) refreshCompanyBlock(ctx context.Context, s *localSessionState, slug string) sessionCompanyBlock {
	lease, err := e.OpenHubProxy(ctx, s.account, slug)
	if err != nil {
		return sessionCompanyBlock{}
	}
	defer lease.Close()
	ctx = lease.ctx
	cred := lease.credential()
	account, bearer := cred.account, cred.bearer
	key := sessionCompanyKey{account, slug, cred.company.API()}
	var ops remote.OpsView
	var opsErr error
	var waiting sync.WaitGroup
	waiting.Go(func() { ops, opsErr = e.hub.Ops(ctx, cred.company, bearer) })
	catalog, catErr := e.hub.Projects(ctx, cred.company, bearer)
	waiting.Wait()
	if remote.Denied(catErr) {
		e.hubDenied(account, slug, bearer)
		return sessionCompanyBlock{}
	}
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	block := e.sessions.company[key]
	if catErr == nil {
		block.catalog = catalog
	}
	if opsErr == nil || remote.HTTPStatus(opsErr) == 404 || remote.HTTPStatus(opsErr) == 501 || remote.Denied(opsErr) {
		block.ops = ops
	}
	if e.sessions.company == nil {
		e.sessions.company = map[sessionCompanyKey]sessionCompanyBlock{}
	}
	e.sessions.company[key] = block
	return block
}

// Reuse the latest complete §8 scan; opening a session must not rescan home.
func (e *Engine) rememberOnboardMissing(account string, companies []OnboardCompany) {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	if e.sessions.onboardMissing == nil {
		e.sessions.onboardMissing = make(map[string]map[string]map[string]bool)
	}
	if e.sessions.onboardMissing[account] == nil {
		e.sessions.onboardMissing[account] = make(map[string]map[string]bool)
	}
	for _, c := range companies {
		missing := make(map[string]bool, len(c.Missing))
		for _, m := range c.Missing {
			missing[m.ProjectID] = true
		}
		e.sessions.onboardMissing[account][c.Slug] = missing
	}
}

func (e *Engine) buildStaticContext(ctx context.Context, s *localSessionState, snapshot []sessionCompanyMap) ContextText {
	blocks := make([]sessionCompanyBlock, len(snapshot))
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	for i, m := range snapshot {
		wg.Go(func() { blocks[i] = e.refreshCompanyBlock(ctx, s, m.slug) })
	}
	wg.Wait()
	missing := make([]map[string]bool, len(snapshot))
	e.sessions.mu.Lock()
	for i, m := range snapshot {
		missing[i] = e.sessions.onboardMissing[s.account][m.slug]
	}
	e.sessions.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "Session: %s\nReport language: pt-BR\n", s.in.ID)
	if s.company != "" {
		fmt.Fprintf(&b, "Company: %s\nProject: %s\n", s.company, s.project)
		if s.company == "lumen" {
			for _, m := range snapshot {
				if m.slug == s.company {
					fmt.Fprintf(&b, "Company display name: %s\n", m.name)
					break
				}
			}
		}
	}
	if s.in.Origin != "" {
		fmt.Fprintf(&b, "Origin session: %s\n", s.in.Origin)
	}
	if s.in.Command != "" {
		fmt.Fprintf(&b, "Open command: %s\n", s.in.Command)
	}
	var maps, rules strings.Builder
	for i, m := range snapshot {
		fmt.Fprintf(&maps, "%s:\n", m.slug)
		if m.slug == "lumen" {
			fmt.Fprintf(&maps, "  Display name: %s\n", m.name)
		}
		block := blocks[i]
		projects := map[string]string{}
		for _, p := range block.catalog {
			projects[p.ID] = "(not mapped)"
			if missing[i][p.ID] || len(projectKeys(ProjectView{Project: p})) == 0 {
				projects[p.ID] = "(not cloned)"
			}
		}
		for id, folder := range m.folders {
			projects[id] = folder
		}
		for _, id := range sortedKeys(projects) {
			fmt.Fprintf(&maps, "  %s → %s\n", id, projects[id])
		}
		if m.slug != s.company {
			continue
		}
		labels := map[string]bool{}
		for _, vm := range block.ops.VMs {
			if label := oneLine(vm.Label, 80); label != "" {
				labels[label] = true
			}
		}
		if len(labels) > 0 {
			fmt.Fprintf(&rules, "Authorized VM labels: %s\n", clipChars(strings.Join(sortedKeys(labels), ", "), 450))
		}
		if manual := trimManual(block.ops.Manual); manual != "" {
			fmt.Fprintf(&rules, "Company rules:\n%s\n", manual)
		}
	}
	b.WriteString(clipChars(maps.String(), max(0, 5800-utf8.RuneCountInString(b.String())-utf8.RuneCountInString(rules.String()))))
	b.WriteString(rules.String())
	return contextText(strings.TrimSpace(b.String()))
}

// Cap both length and word count as a cheap approximation of 600 tokens.
func trimManual(s string) string {
	s = clipChars(strings.TrimSpace(s), 2250)
	words := strings.Fields(s)
	if len(words) > 450 {
		end := 0
		for _, word := range words[:450] {
			end += strings.Index(s[end:], word) + len(word)
		}
		s = s[:end]
	}
	return s
}

func (e *Engine) SessionStatic(ctx context.Context, id string) (ContextText, error) {
	s, err := e.findSession(ctx, id)
	if err != nil {
		return ContextText{}, err
	}
	return s.opened.Context.Static, nil
}

type sessionGit struct {
	root, common, branch string
	dirty                bool
	ahead, behind        string
}

type cachedGitRoot struct {
	root, common string
	at           time.Time
}

var gitRootCache = struct {
	mu    sync.RWMutex
	items map[string]cachedGitRoot
}{items: map[string]cachedGitRoot{}}

func lookupGitRoot(ctx context.Context, cwd string) (string, string, bool) {
	now := time.Now()
	gitRootCache.mu.RLock()
	c, ok := gitRootCache.items[cwd]
	gitRootCache.mu.RUnlock()
	if ok && now.Sub(c.at) < 30*time.Second {
		return c.root, c.common, true
	}
	raw, err := gitInProject(ctx, cwd, "-c", "core.hooksPath=/dev/null", "--no-optional-locks", "rev-parse", "--show-toplevel", "--git-common-dir")
	if err != nil {
		return "", "", false
	}
	paths := strings.Split(strings.TrimRight(string(raw), "\r\n"), "\n")
	if len(paths) != 2 {
		return "", "", false
	}
	root, common := strings.TrimSuffix(paths[0], "\r"), strings.TrimSuffix(paths[1], "\r")
	if !filepath.IsAbs(common) {
		common = filepath.Join(cwd, common)
	}
	if canonical, err := filepath.EvalSymlinks(common); err == nil {
		common = canonical
	}
	gitRootCache.mu.Lock()
	if len(gitRootCache.items) > 256 {
		clear(gitRootCache.items)
	}
	gitRootCache.items[cwd] = cachedGitRoot{root: root, common: common, at: now}
	gitRootCache.mu.Unlock()
	return root, common, true
}

func (e *Engine) readSessionGit(ctx context.Context, cwd string) sessionGit {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	var g sessionGit
	if pathWithin(e.teamsDir(), cwd) {
		return g // a team writes the settings of its copy, and git status runs them
	}
	root, common, ok := lookupGitRoot(ctx, cwd)
	if !ok {
		return g
	}
	g.root, g.common = root, common
	raw, err := gitInProject(ctx, cwd, "-c", "core.hooksPath=/dev/null", "--no-optional-locks", "status", "--porcelain=v2", "--branch", "--no-renames", "--ignore-submodules=all", "-unormal")
	if err != nil {
		return g
	}
	for l := range strings.SplitSeq(string(raw), "\n") {
		switch {
		case strings.HasPrefix(l, "# branch.head "):
			g.branch = strings.TrimSpace(strings.TrimPrefix(l, "# branch.head "))
		case strings.HasPrefix(l, "# branch.ab "):
			f := strings.Fields(l)
			if len(f) == 4 {
				g.ahead, g.behind = f[2], strings.TrimPrefix(f[3], "-")
			}
		case l != "" && !strings.HasPrefix(l, "#"):
			g.dirty = true
		}
	}
	return g
}

func (e *Engine) SessionDelta(ctx context.Context, id, since string) (ContextText, bool, error) {
	s, err := e.findSession(ctx, id)
	if err != nil {
		return ContextText{}, false, err
	}
	var git sessionGit
	var hub sessionHubDelta
	var wg sync.WaitGroup
	wg.Go(func() { git = e.readSessionGit(ctx, s.in.Cwd) })
	wg.Go(func() { hub = e.deltaHub(ctx, s) })
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return ContextText{}, false, err
	}
	var alerts, titles []string
	e.sessions.mu.Lock()
	if e.sessions.all[id] != s {
		e.sessions.mu.Unlock()
		return ContextText{}, false, ErrSessionNotFound
	}
	// Keep git state for local listings and collision matching (mirror uses its own refresh).
	s.view.Branch = git.branch
	localIDs := map[string]bool{}
	for _, sid := range sortedKeys(e.sessions.all) {
		other := e.sessions.all[sid]
		select {
		case <-other.ready:
		default:
			continue
		}
		localIDs[sid] = true
		if sid == id {
			continue
		}
		if samePath(git.common, other.git.common) || samePath(git.root, other.git.root) || samePath(s.in.Cwd, other.in.Cwd) {
			alerts = append(alerts, collision(other.view.Label, other.view.Note, other.view.Branch, other.view.Busy))
		}
	}
	for _, item := range s.inbox {
		if item.Control == nil {
			titles = append(titles, oneLine(item.Body, 60))
		}
	}
	pending := len(titles) + hub.unread
	e.sessions.mu.Unlock()
	for _, p := range hub.peers {
		if !localIDs[p.id] {
			alerts = append(alerts, collision(p.label, p.note, p.branch, p.status != "idle"))
		}
	}
	titles = append(titles, hub.titles...)
	var lines []string
	if len(alerts) > 0 {
		lines = append(lines, "Collision: "+clipChars(strings.Join(alerts, "; "), 170))
	}
	if git.branch != "" {
		line := "Git: " + oneLine(git.branch, 70)
		if git.dirty {
			line += " (dirty)"
		} else {
			line += " (clean)"
		}
		if git.ahead != "" {
			line += " ahead " + git.ahead + ", behind " + git.behind
		}
		lines = append(lines, line)
	}
	if pending > 0 {
		line := "Inbox: " + strconv.Itoa(pending) + " pending"
		if len(titles) > 0 {
			line += " — " + clipChars(strings.Join(titles[:min(3, len(titles))], "; "), 175)
		}
		lines = append(lines, line)
	}
	if len(hub.board) > 0 {
		lines = append(lines, "Board: "+clipChars(strings.Join(hub.board, "; "), 125))
	}
	if hub.openTasks > 0 {
		lines = append(lines, "Company board: "+strconv.Itoa(hub.openTasks)+" open (read_board)")
	}
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	if e.sessions.all[id] != s {
		return ContextText{}, false, ErrSessionNotFound
	}
	if slices.Contains(s.handoffHashes, since) {
		s.handoff = ""
		s.handoffHashes = nil
	}
	if s.handoff != "" {
		lines = append([]string{"Handoff: " + oneLine(s.handoff, 190)}, lines...)
	}
	value := contextText(clipChars(strings.Join(lines, "\n"), 800))
	if s.handoff != "" && !slices.Contains(s.handoffHashes, value.Hash) {
		const maxHandoffHashes = 16
		if len(s.handoffHashes) == maxHandoffHashes {
			copy(s.handoffHashes, s.handoffHashes[1:])
			s.handoffHashes = s.handoffHashes[:maxHandoffHashes-1]
		}
		s.handoffHashes = append(s.handoffHashes, value.Hash)
	}

	return value, value.Hash != since, nil
}

func collision(label, note, branch string, busy bool) string {
	state := "idle"
	if busy {
		state = "busy"
	}
	text := oneLine(label, 32)
	if branch != "" {
		text += "@" + oneLine(branch, 28)
	}
	text += " (" + state
	if note != "" {
		text += ": " + oneLine(note, 90)
	}
	return text + ")"
}

type deltaPeer struct{ id, label, note, branch, status string }
type sessionHubDelta struct {
	unread        int
	openTasks     int // on the company board
	titles, board []string
	peers         []deltaPeer
}

func (e *Engine) deltaHub(ctx context.Context, s *localSessionState) (out sessionHubDelta) {
	lease, ok := e.sessionLease(ctx, s, s.company)
	if !ok {
		return
	}
	defer lease.Close()
	cred := lease.credential()
	ctx, cancel := context.WithTimeout(lease.ctx, 1200*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	call := func(name string, args map[string]any) map[string]any {
		data, err := e.hub.CallToolAs(ctx, cred.company, cred.bearer, s.in.ID, name, args)
		if remote.Denied(err) {
			e.hubDenied(s.account, s.company, cred.bearer)
		}
		return data
	}
	wg.Go(func() {
		data := call("get_status", map[string]any{"scope": "me"})
		inbox, _ := data["inbox"].(map[string]any)
		if n, ok := inbox["unread"].(float64); ok && n >= 0 && n < 1e9 {
			out.unread = int(n)
		}
		board, _ := data["board"].(map[string]any)
		if n, ok := board["open"].(float64); ok && n > 0 && n < 1e9 {
			out.openTasks = int(n)
		}
		for _, item := range objects(inbox["asks_for_me"]) {
			if p := stringField(item, "project"); p != "" && p != s.project {
				continue
			}
			if title := oneLine(stringField(item, "title"), 60); title != "" {
				out.titles = append(out.titles, title)
			}
		}
	})
	wg.Go(func() {
		data := call("get_status", map[string]any{"scope": "project", "project": s.project})
		seen := map[string]bool{}
		for _, item := range objects(data["board"]) {
			task := oneLine(stringField(item, "task"), 60)
			if task == "" {
				continue
			}
			if seen[task] {
				continue
			}
			seen[task] = true
			if stringField(item, "kind") != "done" {
				out.board = append(out.board, task)
			}
			if len(out.board) == 3 {
				break
			}
		}
	})
	wg.Go(func() {
		data := call("list_sessions", map[string]any{"project": s.project})
		for _, person := range objects(data["people"]) {
			for _, item := range objects(person["sessions"]) {
				id, status := stringField(item, "session_id"), stringField(item, "status")
				if id == "" || id == s.in.ID || (status != "working" && status != "active" && status != "idle") {
					continue
				}
				out.peers = append(out.peers, deltaPeer{id, stringField(item, "label"), stringField(item, "note"), stringField(item, "branch"), status})
			}
		}
		sort.Slice(out.peers, func(i, j int) bool { return out.peers[i].id < out.peers[j].id })
	})
	wg.Wait()
	return
}
func objects(value any) []map[string]any {
	list, _ := value.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, x := range list {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}
func stringField(m map[string]any, key string) string { s, _ := m[key].(string); return s }

type sessionLaunch struct {
	account, company, cwd, origin, text string
	until                               time.Time
}

func (e *Engine) rememberSessionLaunch(account, company, id string, open OpenArgs, until time.Time) {
	if open.OriginSession == "" {
		return
	}
	text := strings.TrimSpace(open.Title + "\n" + open.Skill + "\n" + open.Prompt)
	if text == "" || localSecret(text) {
		return
	}
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	if e.sessions.launches == nil {
		e.sessions.launches = make(map[string]sessionLaunch)
	}
	for k, l := range e.sessions.launches {
		if !l.until.After(e.opt.Now()) {
			delete(e.sessions.launches, k)
		}
	}
	if len(e.sessions.launches) < 256 {
		e.sessions.launches[id] = sessionLaunch{account, company, open.Cwd, open.OriginSession, oneLine(text, 190), until}
	}
}
func (e *Engine) takeSessionLaunch(s *localSessionState) string {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	l, ok := e.sessions.launches[s.in.Command]
	if !ok || !l.until.After(e.opt.Now()) || l.account != s.account || l.company != s.company || l.origin != s.in.Origin || !samePath(l.cwd, s.in.Cwd) {
		return ""
	}
	delete(e.sessions.launches, s.in.Command)
	return l.text
}
