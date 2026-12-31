package engine

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"megamind/node/internal/channels"
	"megamind/node/internal/fsx"
	"megamind/node/internal/mcp"
	"megamind/node/internal/redact"
	"megamind/node/internal/remote"
)

// The senses of the hive (docs/design/hive.md): what its session may read, and
// what mm looks at for it, with no model.

// A test build looks more often (-ldflags -X). An owner chooses how many of
// these rounds of 15 minutes there are between two looks.
var (
	hiveLook     = "15m"
	hiveEvery, _ = time.ParseDuration(hiveLook)
)

const hiveRound = 15 // minutes

type hiveState struct {
	clone, tell chan struct{} // do not wait for the next round

	mu   sync.Mutex
	said map[string]string // the last trouble of each source, so that the log has it once
	// Of the clones (hive_projects.go), by company and project.
	next    map[[2]string]time.Time
	trouble map[[2]string]string
	sees    map[[2]string]hiveSight // by account and company
	rest    map[[2]string]int       // rounds to sit out before the next look
}

type hiveSight struct {
	at       time.Time
	projects []string
}

func newHiveState() hiveState {
	return hiveState{clone: make(chan struct{}, 1), tell: make(chan struct{}, 1), said: map[string]string{}, rest: map[[2]string]int{},
		next: map[[2]string]time.Time{}, trouble: map[[2]string]string{}, sees: map[[2]string]hiveSight{}}
}

// everyHiveCompany calls do for each company of the account in use.
func (e *Engine) everyHiveCompany(ctx context.Context, soon chan struct{}, do func(ctx context.Context, account, slug string)) {
	for pause(ctx, hiveEvery, soon) {
		account := e.activeAccount()
		for _, c := range e.Companies() {
			if c.Enrolled && ctx.Err() == nil {
				do(ctx, account, c.Slug)
			}
		}
	}
}

// hiveTrouble logs what a source says when it is not what it said last.
func (e *Engine) hiveTrouble(source string, err error) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	e.hive.mu.Lock()
	again := e.hive.said[source] == text
	e.hive.said[source] = text
	e.hive.mu.Unlock()
	if !again && text != "" {
		e.logf("mm: hive: %s: %s", source, text)
	}
}

// companyReader reads the chats the person allowed for those of projects that
// have a folder here.
func (e *Engine) companyReader(account, slug string, projects []string, live func() bool) *channels.Reader {
	e.mu.Lock()
	defer e.mu.Unlock()
	b, err := e.bindingLocked(account, slug)
	if err != nil {
		return nil
	}
	a := e.st.Accounts[account]
	site := b.dev.Company.Origin()
	server, prefs := a.signedInAt(site), a.Prefs[slug]
	if site == "" || server == nil || server.Identity.ID == "" || prefs == nil || prefs.Server != site {
		return nil
	}
	person, mapped := server.Identity.ID, maps.Clone(prefs.Projects)
	return &channels.Reader{Client: channels.Client{Layout: e.opt.Layout, Account: account}, Live: live,
		Allowed: func(p channels.Project) bool {
			return p.Server == site && p.Person == person && p.Company == slug && mapped[p.Key] != "" && slices.Contains(projects, p.Key)
		}}
}

// hiveTeam is the hive of the company while it is on and runs here, with the
// projects it may look at now.
func (e *Engine) hiveTeam(ctx context.Context, lease *HubProxy) (remote.Team, error) {
	teams, err := e.hub.Teams(ctx, lease.Company, lease.bearer)
	here := slices.IndexFunc(teams, func(t remote.Team) bool { return t.Kind == "hive" && t.Enabled && t.Device == lease.dev.DeviceID })
	if err == nil && here < 0 {
		err = errors.New("no hive runs here")
	}
	if err != nil {
		return remote.Team{}, err
	}
	return teams[here], nil
}

// hiveSees are the projects a run of the hive may look at now, not when it began:
// one can be hidden or made private since. Without an answer it sees none.
func (e *Engine) hiveSees(ctx context.Context, r *teamRun) ([]string, error) {
	key, now := [2]string{r.Account, r.Company}, e.opt.Now()
	e.hive.mu.Lock()
	sight, ok := e.hive.sees[key]
	e.hive.mu.Unlock()
	if !ok || now.Sub(sight.at).Abs() >= time.Minute {
		lease, err := e.teamLease(ctx, r)
		if err != nil {
			return nil, err
		}
		defer lease.Close()
		team, err := e.hiveTeam(lease.ctx, lease)
		if err != nil {
			return nil, err
		}
		sight = hiveSight{now, team.Projects}
		e.hive.mu.Lock()
		e.hive.sees[key] = sight
		e.hive.mu.Unlock()
	}
	return slices.DeleteFunc(slices.Clone(sight.projects), func(p string) bool { return !slices.Contains(r.Projects, p) }), nil
}

// HiveChannels is read_channels of a run of the hive, and of no other session
// with a team's token.
func (e *Engine) HiveChannels(ctx context.Context, team TeamSession) *mcp.ChannelSession {
	r := e.teamRunCopy(team.Command)
	if r == nil || !r.theHive() {
		return nil
	}
	reader := func(ctx context.Context) *channels.Reader {
		projects, err := e.hiveSees(ctx, r)
		if err != nil {
			return nil
		}
		return e.companyReader(r.Account, r.Company, projects, func() bool {
			now := e.teamRunCopy(team.Command)
			return now != nil && now.Session == team.Session && !e.teamElsewhere(now) && e.activeAccount() == now.Account
		})
	}
	return &mcp.ChannelSession{Company: team.Company,
		Read: func(ctx context.Context, q mcp.ChannelRequest) (any, error) {
			reader := reader(ctx)
			if reader == nil {
				return nil, errChannelsUnavailable
			}
			page, err := reader.Read(ctx, channels.Request(q))
			if err == nil && len(page.Items) > 0 { // a stranger can name a chat, too
				err = e.hiveOutside(ctx, r, &page)
			}
			if err != nil || !reader.Live() {
				return nil, errChannelsUnavailable
			}
			return page, nil
		},
		Issued: func(raw json.RawMessage) bool {
			var sources []channels.Source
			reader := reader(ctx)
			return reader != nil && json.Unmarshal(raw, &sources) == nil && reader.Issued(sources)
		},
	}
}

// hiveOutside marks a session that opened a chat, for good, and tells the server
// before the session sees a word: whatever it asks for next is outside there.
// page, if it is one of a chat, is what the session may not repeat.
func (e *Engine) hiveOutside(ctx context.Context, r *teamRun, page *channels.Page) error {
	if err := e.keepChannelsPrivate(r.Session); err != nil {
		return err
	}
	e.teams.mu.Lock()
	live := e.teams.runs[r.Command]
	if live == nil || live.Over != "" {
		e.teams.mu.Unlock()
		return errTeamElsewhere
	}
	live.Private = true
	if page != nil {
		if !live.Heard {
			live.Heard, live.heard = true, channels.NewHeard()
		}
		if live.heard != nil {
			live.heard.Add(*page, append([]string{live.Company}, live.Projects...)...)
		}
	}
	e.saveTeamRunsLocked()
	e.teams.mu.Unlock()
	cost, model := r.measure()
	return e.workingTeamRun(ctx, r, cost, model)
}

// repeats says what of a chat or an email is in text, or "". mm keeps what it
// showed only in memory: after a restart it cannot tell, and no text is clean.
func (r *teamRun) repeats(text string) string {
	switch {
	case !r.Heard || strings.TrimSpace(text) == "":
		return ""
	case r.heard == nil:
		return "words that mm cannot compare with it any more, because it started again. Report now with reply_request"
	}
	return r.heard.In(text)
}

// HiveSays refuses a call to the server with words of a chat or an email in it.
// The report of a run that mm cannot compare any more goes: settleTeamRun takes
// its words out.
func (e *Engine) HiveSays(command, tool, text string) error {
	e.teams.mu.Lock()
	defer e.teams.mu.Unlock()
	r := e.teams.runs[command]
	if r == nil || tool == "reply_request" && r.heard == nil {
		return nil
	}
	if what := r.repeats(text); what != "" {
		return &TeamError{"private_words", "Not sent. What you read in a chat or an email stays on this computer, and this has " + what + ". Describe the problem in your own words: what is wrong, where, and what must be true."}
	}
	return nil
}

// hiveSeen is what mm said already, or found there at its first look. It has
// tags and numbers, no text, name or number of a phone.
type hiveSeen struct {
	Chats map[string]*chatSeen `json:"chats"` // by the tag read_channels takes
	Repos map[string]*repoSeen `json:"repos"` // owner/name
}

type chatSeen struct {
	// Since is the newest message of the first look: when later ones are
	// deleted, older ones come into view that are not new.
	Since time.Time `json:"since"`
	Refs  []string  `json:"refs"`
}

type repoSeen struct {
	Issue  int      `json:"issue"`  // the highest number
	Failed []string `json:"failed"` // commits
}

// sighting is a signal, and what to remember once the server has it.
type sighting struct {
	remote.Signal
	done func()
}

// lookAround finds what is new and says it to the server whose hive runs here.
func (e *Engine) lookAround(ctx context.Context, account, slug string) {
	e.mu.Lock()
	knows := slices.Contains(e.statusLocked(account, slug).features, HiveFeature)
	e.mu.Unlock()
	if !knows {
		return
	}
	lease, err := e.OpenHubProxy(ctx, account, slug)
	if err != nil {
		return // signed out or away; the next round looks again
	}
	defer lease.Close()
	ctx, cancel := context.WithTimeout(lease.ctx, hiveEvery)
	defer cancel()
	team, err := e.hiveTeam(ctx, lease)
	if err != nil {
		return // off, or on another computer
	}
	if !e.hiveLooks(account, slug, team.LookMinutes) {
		return
	}
	defer wake(e.hive.tell)
	file := e.hiveSeenFile(lease)
	raw, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		e.hiveTrouble("what it saw", err)
		return
	}
	var seen hiveSeen
	if json.Unmarshal(raw, &seen) != nil || seen.Chats == nil || seen.Repos == nil { // none yet, or broken: a first look, which posts nothing
		seen = hiveSeen{Chats: map[string]*chatSeen{}, Repos: map[string]*repoSeen{}}
	}
	found := e.lookAtChats(ctx, account, slug, team.Projects, &seen)
	found = append(found, e.lookAtGitHub(ctx, slug, team.Projects, &seen)...)
	projects := map[string][]sighting{}
	for _, s := range found {
		projects[s.Project] = append(projects[s.Project], s)
	}
	for project, all := range projects { // a project the server refuses holds no other back
		for some := range slices.Chunk(all, 100) {
			err := e.postSignals(ctx, lease, some)
			if signalRefused(err) && len(some) > 1 {
				// A stranger chose some of these words: what is wrong with one must
				// not hide the others.
				for i := range some {
					if err = e.postSignals(ctx, lease, some[i:i+1]); err != nil && !signalRefused(err) {
						break
					}
				}
			}
			e.hiveTrouble("signals of "+project, err)
			if err != nil && !signalRefused(err) {
				break // the oldest first, or a later number would hide it
			}
		}
	}
	raw, _ = json.Marshal(seen)
	if err := errors.Join(fsx.ProtectDir(filepath.Dir(file)), fsx.WriteFile(file, raw)); err != nil {
		e.hiveTrouble("what it saw", err)
	}
}

// hiveLooks says if this round is one to look in. What the owner chose counts
// from the next round on, also when it is less than before.
func (e *Engine) hiveLooks(account, slug string, minutes int) bool {
	key, most := [2]string{account, slug}, max(1, minutes/hiveRound)-1
	e.hive.mu.Lock()
	defer e.hive.mu.Unlock()
	if left := min(e.hive.rest[key], most); left > 0 {
		e.hive.rest[key] = left - 1
		return false
	}
	e.hive.rest[key] = most
	return true
}

// hiveSeenFile is written at the end of each look.
func (e *Engine) hiveSeenFile(lease *HubProxy) string {
	return filepath.Join(e.opt.Layout.State, "hive", lease.slug+"-"+teamDirKey(lease.account, lease.Company.Origin(), lease.dev.User)+".json")
}

func signalRefused(err error) bool {
	status := remote.HTTPStatus(err)
	return status == http.StatusBadRequest || status == http.StatusNotFound
}

// postSignals remembers what the server took, and the one it will never take.
func (e *Engine) postSignals(ctx context.Context, lease *HubProxy, some []sighting) error {
	signals := make([]remote.Signal, len(some))
	for i, s := range some {
		signals[i] = s.Signal
	}
	err := e.hub.Signals(ctx, lease.Company, lease.bearer, signals)
	if err == nil || signalRefused(err) && len(some) == 1 {
		for _, s := range some {
			s.done()
		}
	}
	return err
}

// lookAtChats makes one signal of what is new in a chat.
func (e *Engine) lookAtChats(ctx context.Context, account, slug string, projects []string, seen *hiveSeen) (found []sighting) {
	reader := e.companyReader(account, slug, projects, func() bool { return ctx.Err() == nil })
	if reader == nil {
		return nil
	}
	known := map[string]bool{}
	for _, c := range seen.Chats {
		for _, ref := range c.Refs {
			known[ref] = true
		}
	}
	sights, err := reader.Look(ctx, func(ref string) bool { return known[ref] })
	e.hiveTrouble("chats", err)
	for _, s := range sights {
		chat := seen.Chats[s.Chat]
		first := chat == nil
		if first {
			chat = &chatSeen{Since: e.opt.Now()}
			if len(s.New) > 0 {
				chat.Since = s.New[0].At
			}
			seen.Chats[s.Chat] = chat
		}
		refs := make([]string, len(s.New)) // oldest first, as they are forgotten
		newest := ""
		for i, m := range s.New {
			refs[len(refs)-1-i] = m.Ref
			if newest == "" && m.At.After(chat.Since) {
				newest = m.Ref
			}
		}
		done := func() {
			chat.Refs = append(chat.Refs, refs...)
			chat.Refs = chat.Refs[max(0, len(chat.Refs)-256):]
		}
		if first || newest == "" {
			done()
			continue
		}
		found = append(found, sighting{remote.Signal{Key: newest, Kind: s.Channel, Project: s.Project, Ref: s.Chat, Outside: true}, done})
	}
	return found
}

// lookAtGitHub looks at the repositories of the projects that have a folder here.
func (e *Engine) lookAtGitHub(ctx context.Context, slug string, mine []string, seen *hiveSeen) (found []sighting) {
	projects, err := e.projects(ctx, slug, true)
	e.hiveTrouble("projects", err)
	looked := map[string]bool{}
	for _, p := range projects {
		for _, key := range p.RepoKeys {
			repo, ok := strings.CutPrefix(key, "github.com/")
			if !ok || p.Folder == "" || !slices.Contains(mine, p.ID) || looked[repo] || githubCloneName("https://"+key) == "" {
				continue
			}
			looked[repo] = true
			now, err := askGitHub(ctx, repo)
			e.hiveTrouble("GitHub "+repo, err)
			if err != nil {
				continue
			}
			old := seen.Repos[repo]
			first := old == nil
			if first {
				old = &repoSeen{}
				seen.Repos[repo] = old
			}
			news := now.news(repo, p.ID, old)
			for i, s := range news {
				// What is old stays old, but a main that is red now is news: the server has
				// to know it before something lands on it.
				if first && (i < len(news)-1 || s.Kind != "github_check") {
					s.done()
				} else {
					found = append(found, s)
				}
			}
		}
	}
	return found
}

// gitHubNow is the answer to gitHubQuery.
type gitHubNow struct {
	Issues struct {
		Nodes []struct {
			Number            int
			Title             string
			AuthorAssociation string
		}
	}
	DefaultBranchRef *struct {
		Name   string
		Target struct {
			History struct {
				Nodes []struct {
					Oid               string
					StatusCheckRollup *struct{ State string }
				}
			}
		}
	}
}

// gitHubQuery only reads. Repositories are its variables, never part of it.
const gitHubQuery = `query($owner:String!,$name:String!){repository(owner:$owner,name:$name){
issues(states:OPEN,first:50,orderBy:{field:CREATED_AT,direction:DESC}){nodes{number title authorAssociation}}
defaultBranchRef{name target{...on Commit{history(first:10){nodes{oid statusCheckRollup{state}}}}}}}}`

func askGitHub(ctx context.Context, repo string) (*gitHubNow, error) {
	var now gitHubNow
	return &now, queryGitHub(ctx, repo, gitHubQuery, &now)
}

// plainTitle is one line of at most 200 bytes. The server refuses what a person
// could not see (hiddenRune there), and an emoji can have such a character.
func plainTitle(s string) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if !unicode.IsSpace(r) && (unicode.IsControl(r) || r == utf8.RuneError || unicode.In(r, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)) {
			return -1
		}
		return r
	}, redact.Text(s))), " ")
	return strings.ToValidUTF8(s[:min(len(s), 200)], "")
}

// news is what is open now and not in old.
func (g *gitHubNow) news(repo, project string, old *repoSeen) (found []sighting) {
	for _, i := range slices.Backward(g.Issues.Nodes) {
		if i.Number <= old.Issue {
			continue
		}
		found = append(found, sighting{remote.Signal{Key: "github:" + repo + ":issue:" + strconv.Itoa(i.Number), Kind: "github_issue", Project: project,
			Title: plainTitle(i.Title), Ref: strconv.Itoa(i.Number),
			Outside: i.AuthorAssociation != "MEMBER" && i.AuthorAssociation != "OWNER"},
			func() { old.Issue = max(old.Issue, i.Number) }})
	}
	if g.DefaultBranchRef == nil {
		return found
	}
	issues := len(found)
	for _, c := range g.DefaultBranchRef.Target.History.Nodes {
		if c.StatusCheckRollup == nil || !gitCommitRule.MatchString(c.Oid) {
			continue
		}
		state := c.StatusCheckRollup.State
		if state == "SUCCESS" {
			break // what failed before this one is repaired
		}
		if state != "FAILURE" && state != "ERROR" || slices.Contains(old.Failed, c.Oid) {
			continue
		}
		branch := g.DefaultBranchRef.Name
		found = append(found, sighting{remote.Signal{Key: "github:" + repo + ":check:" + c.Oid, Kind: "github_check", Project: project,
			Title: plainTitle("Checks fail at " + c.Oid[:12] + " on " + branch), Ref: c.Oid},
			func() {
				old.Failed = append(old.Failed, c.Oid)
				old.Failed = old.Failed[max(0, len(old.Failed)-64):]
			}})
	}
	slices.Reverse(found[issues:]) // oldest first
	return found
}

// teamPrivate reports whether the run opened a chat or an email.
func (e *Engine) teamPrivate(r *teamRun) bool {
	e.teams.mu.Lock()
	defer e.teams.mu.Unlock()
	live := e.teams.runs[r.Command]
	return live != nil && live.Private
}
