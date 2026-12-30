package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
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

const hiveEvery = 5 * time.Minute

type hiveState struct {
	clone chan struct{} // do not wait for the next round

	mu   sync.Mutex
	said map[string]string // the last trouble of each source, so that the log has it once
	// Of the clones (hive_projects.go), by company and project.
	next    map[[2]string]time.Time
	trouble map[[2]string]string
}

func newHiveState() hiveState {
	return hiveState{clone: make(chan struct{}, 1), said: map[string]string{},
		next: map[[2]string]time.Time{}, trouble: map[[2]string]string{}}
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

// companyReader reads the chats the person allowed for any project of the
// company that has a folder here.
func (e *Engine) companyReader(account, slug string, live func() bool) *channels.Reader {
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
			return p.Server == site && p.Person == person && p.Company == slug && mapped[p.Key] != ""
		}}
}

// HiveChannels is read_channels of a run of the hive, and of no other session
// with a team's token.
func (e *Engine) HiveChannels(team TeamSession) *mcp.ChannelSession {
	if !team.Hive {
		return nil
	}
	r := e.teamRunCopy(team.Command)
	if r == nil {
		return nil
	}
	reader := e.companyReader(r.Account, r.Company, func() bool {
		now := e.teamRunCopy(team.Command)
		return now != nil && now.Session == team.Session && !e.teamElsewhere(now) && e.activeAccount() == now.Account
	})
	if reader == nil {
		return nil
	}
	return &mcp.ChannelSession{Company: team.Company,
		Read: func(ctx context.Context, q mcp.ChannelRequest) (any, error) {
			page, err := reader.Read(ctx, channels.Request(q))
			if err == nil && len(page.Items) > 0 { // a stranger can name a chat, too
				err = e.hiveOutside(ctx, r)
			}
			if err != nil || !reader.Live() {
				return nil, errChannelsUnavailable
			}
			return page, nil
		},
		Issued: func(raw json.RawMessage) bool {
			var sources []channels.Source
			return json.Unmarshal(raw, &sources) == nil && reader.Issued(sources)
		},
	}
}

// hiveOutside marks a session that opened a chat, for good, and tells the server
// before the session sees a word: whatever it asks for next is outside there.
func (e *Engine) hiveOutside(ctx context.Context, r *teamRun) error {
	if err := e.keepChannelsPrivate(r.Session); err != nil {
		return err
	}
	e.teams.mu.Lock()
	live := e.teams.runs[r.Command]
	if live == nil || live.Over != "" {
		e.teams.mu.Unlock()
		return errTeamElsewhere
	}
	if !live.Private {
		live.Private = true
		e.saveTeamRunsLocked()
	}
	e.teams.mu.Unlock()
	cost, model := r.measure()
	return e.workingTeamRun(ctx, r, cost, model)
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
	teams, err := e.hub.Teams(ctx, lease.Company, lease.bearer)
	if err != nil || !slices.ContainsFunc(teams, func(t remote.Team) bool { return t.Kind == "hive" && t.Enabled && t.Device == lease.dev.DeviceID }) {
		return // off, or on another computer
	}
	dir := filepath.Join(e.opt.Layout.State, "hive")
	file := filepath.Join(dir, slug+"-"+teamDirKey(account, lease.Company.Origin(), lease.dev.User)+".json")
	raw, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		e.hiveTrouble("what it saw", err)
		return
	}
	var seen hiveSeen
	if json.Unmarshal(raw, &seen) != nil || seen.Chats == nil || seen.Repos == nil { // none yet, or broken: a first look, which posts nothing
		seen = hiveSeen{Chats: map[string]*chatSeen{}, Repos: map[string]*repoSeen{}}
	}
	found := e.lookAtChats(ctx, account, slug, &seen)
	found = append(found, e.lookAtGitHub(ctx, slug, &seen)...)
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
	if err := errors.Join(fsx.ProtectDir(dir), fsx.WriteFile(file, raw)); err != nil {
		e.hiveTrouble("what it saw", err)
	}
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
func (e *Engine) lookAtChats(ctx context.Context, account, slug string, seen *hiveSeen) (found []sighting) {
	reader := e.companyReader(account, slug, func() bool { return ctx.Err() == nil })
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
func (e *Engine) lookAtGitHub(ctx context.Context, slug string, seen *hiveSeen) (found []sighting) {
	projects, err := e.projects(ctx, slug, true)
	e.hiveTrouble("projects", err)
	looked := map[string]bool{}
	for _, p := range projects {
		for _, key := range p.RepoKeys {
			repo, ok := strings.CutPrefix(key, "github.com/")
			if !ok || p.Folder == "" || looked[repo] || githubCloneName("https://"+key) == "" {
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
			for _, s := range now.news(repo, p.ID, old) {
				if first {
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

// askGitHub uses the person's gh, which has the login; mm never sees it.
func askGitHub(ctx context.Context, repo string) (*gitHubNow, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	owner, name, _ := strings.Cut(repo, "/")
	cmd := exec.CommandContext(ctx, "gh", "api", "graphql", "--hostname", "github.com", "-f", "owner="+owner, "-f", "name="+name, "-f", "query="+gitHubQuery)
	cmd.Dir, cmd.WaitDelay = os.TempDir(), time.Second
	cmd.Env = append(cmd.Environ(), "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	var out struct {
		Data struct{ Repository *gitHubNow }
	}
	// gh fails also when one part of the answer is missing; the rest counts.
	if json.Unmarshal(raw, &out) == nil && out.Data.Repository != nil {
		return out.Data.Repository, nil
	}
	if err == nil {
		err = errors.New("no such repository")
	}
	return nil, fmt.Errorf("%w %s", err, oneLine(stderr.String(), 200))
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
	return found
}

// teamPrivate reports whether the run opened a chat or an email.
func (e *Engine) teamPrivate(r *teamRun) bool {
	e.teams.mu.Lock()
	defer e.teams.mu.Unlock()
	live := e.teams.runs[r.Command]
	return live != nil && live.Private
}
