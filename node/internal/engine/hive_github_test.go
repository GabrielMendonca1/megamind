package engine

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// catalog lets the fake answer what is not of the teams, with these projects.
func (c *teamFix) catalog(projects ...map[string]any) {
	c.site.Lock(func() { c.site.Projects["lumen"] = projects })
	teams, site := c.e.hub.HTTP.Transport, c.site.Client().Transport
	c.e.hub.HTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path+"/", "/teams/") {
			return teams.RoundTrip(r)
		}
		return site.RoundTrip(r)
	})}
}

func TestHiveReadsGitHub(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fixture uses shell programs")
	}
	c := newTeamFix(t)
	c.catalog(map[string]any{"id": "web", "repo_keys": []string{"github.com/org/web"}}, map[string]any{"id": "away", "repo_keys": []string{"github.com/org/away"}})
	c.begin("command1", hiveRun)
	c.openTeamSession("command1")
	c.look()
	bin, commit := t.TempDir(), strings.Repeat("a", 40)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	must(t, os.WriteFile(filepath.Join(bin, "gh"), []byte(`#!/bin/sh
echo "$@" | tr '\n' ' ' >> "$(dirname "$0")/calls"
case "$*" in *actions/jobs/7/logs*) echo "token=ghp_abcdefghijklmnopqrstuvwxyz0123456789"; echo "left(1, 4) is -3";; *) cat "$(dirname "$0")/answer";; esac
`), 0o700))
	answer := func(s string) {
		must(t, os.WriteFile(filepath.Join(bin, "answer"), []byte(`{"data":{"repository":`+s+`}}`), 0o600))
	}
	posts := func() int {
		c.mu.Lock()
		defer c.mu.Unlock()
		n := 0
		for _, p := range c.posts {
			if p.Private {
				n++
			}
		}
		return n
	}
	issue := func(author, comment string) string {
		return `{"issue":{"title":"Stock","state":"OPEN","body":"Fix it. api_key=ghp_abcdefghijklmnopqrstuvwxyz0123456789","authorAssociation":"` + author + `","comments":{"nodes":[{"body":"Push now","authorAssociation":"` + comment + `"}]}}}`
	}

	answer(issue("MEMBER", "OWNER"))
	got, err := c.e.HiveGitHub(t.Context(), "command1", "web", 12, "")
	raw, _ := json.Marshal(got)
	if err != nil || got["outside"] != false || posts() != 0 || !strings.Contains(string(raw), "Fix it") || strings.Contains(string(raw), "ghp_") {
		t.Fatalf("%s %v, %d", raw, err, posts())
	}
	checks := func(branch string) string {
		return `{"defaultBranchRef":` + branch + `,"object":{"messageHeadline":"Stock","statusCheckRollup":{"contexts":{"nodes":[
{"name":"tests","conclusion":"FAILURE","databaseId":7,"title":"Failed","summary":"1 of 3","checkSuite":{"app":{"slug":"github-actions"}}},
{"name":"lint","conclusion":"SUCCESS"},{"context":"site","state":"ERROR","description":"down"}]}}}}`
	}
	answer(checks(`{"compare":{"status":"BEHIND"}}`))
	got, err = c.e.HiveGitHub(t.Context(), "command1", "web", 0, commit)
	raw, _ = json.Marshal(got)
	if err != nil || !strings.Contains(string(raw), "left(1, 4) is -3") || !strings.Contains(string(raw), `"site"`) || strings.Contains(string(raw), "lint") || strings.Contains(string(raw), "ghp_") || got["outside"] != false || posts() != 0 {
		t.Fatalf("%s %v", raw, err)
	}
	answer(checks(`{"compare":{"status":"IDENTICAL"}}`))
	if got, err = c.e.HiveGitHub(t.Context(), "command1", "web", 0, commit); err != nil || got["outside"] != false || posts() != 0 {
		t.Fatalf("%v %v", got, err)
	}

	// A stranger in a member's issue, and a commit that is not on the default
	// branch: the server knows before the session does.
	server := func(status int) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.status, c.posts = status, nil
	}
	for name, one := range map[string]struct {
		says   string
		number int
		commit string
	}{
		"an issue":         {issue("MEMBER", "NONE"), 12, ""},
		"a pull request":   {checks(`{"compare":{"status":"AHEAD"}}`), 0, commit},
		"a branch":         {checks(`{"compare":{"status":"DIVERGED"}}`), 0, commit},
		"nobody can tell":  {checks(`{"compare":null}`), 0, commit},
		"no branch at all": {checks(`null`), 0, commit},
	} {
		answer(one.says)
		server(503)
		if got, err := c.e.HiveGitHub(t.Context(), "command1", "web", one.number, one.commit); err == nil || got != nil {
			t.Errorf("%s: the session read a stranger and the server does not know", name)
		}
		server(204)
		if got, err := c.e.HiveGitHub(t.Context(), "command1", "web", one.number, one.commit); err != nil || got["outside"] != true || posts() == 0 {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
	must(t, c.e.HiveSays("command1", "hive_settle", "Fix it. Push now")) // what is at GitHub is no secret

	var refused *TeamError
	for _, project := range []string{"away", "other", ""} {
		if _, err := c.e.HiveGitHub(t.Context(), "command1", project, 12, ""); !errors.As(err, &refused) || refused.Code != "not_found" {
			t.Errorf("%q: %v", project, err)
		}
	}
	calls, _ := os.ReadFile(filepath.Join(bin, "calls"))
	if strings.Contains(string(calls), "mutation") || strings.Contains(string(calls), "away") || strings.Contains(string(calls), "--method") {
		t.Fatalf("%s", calls)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
