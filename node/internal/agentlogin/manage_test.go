package agentlogin

import (
	"context"
	"errors"
	"testing"
)

func TestManage(t *testing.T) {
	const (
		auth  = `{"anthropic":{"type":"oauth","access":"a"},"google":{"type":"api_key","key":"g"},"codex2":{"access":"new"}}`
		saved = `{"version":1,"active":{"anthropic":"one","openrouter":"daniel","codex2":"old"},"accounts":{"anthropic":{"one":{"type":"oauth","access":"a"},"two":{"type":"oauth","access":"b"}},"openrouter":{"daniel":{"type":"api_key","key":"k"}},"codex2":{"old":{"access":"previous"}}}}`
	)
	real := runAgent
	defer func() { runAgent = real }()
	for name, tc := range map[string]struct {
		change      Change
		line        string // what the Agent is told; empty: it never runs
		auth, saved string // what the Agent leaves behind; empty: unchanged
		want        error
	}{
		"rename": {Change{"rename", "anthropic", "one", "work"}, "/accounts rename anthropic one work", "",
			`{"active":{"anthropic":"work"},"accounts":{"anthropic":{"work":{"type":"oauth","access":"a"},"two":{"type":"oauth","access":"b"}}}}`, nil},
		"rename that lost the current one": {Change{"rename", "anthropic", "one", "work"}, "/accounts rename anthropic one work", "",
			`{"active":{},"accounts":{"anthropic":{"work":{"type":"oauth","access":"a"}}}}`, ErrUnconfirmed},
		"remove": {Change{"remove", "anthropic", "two", ""}, "/accounts remove anthropic two", "",
			`{"active":{"anthropic":"one"},"accounts":{"anthropic":{"one":{"type":"oauth","access":"a"}}}}`, nil},
		"remove the only one":         {Change{"remove", "openrouter", "daniel", ""}, "/accounts remove openrouter daniel", "", `{"active":{},"accounts":{}}`, nil},
		"an Agent that cannot do it":  {Change{"remove", "openrouter", "daniel", ""}, "/accounts remove openrouter daniel", "", "", ErrUnconfirmed},
		"remove a login with no name": {Change{"remove", "google", "", ""}, "/accounts remove google", `{"anthropic":{"type":"oauth","access":"a"}}`, "", nil},
		"name the current login": {Change{"save", "google", "key", ""}, "/accounts save google key", "",
			`{"active":{"google":"key"},"accounts":{"google":{"key":{"type":"api_key","key":"g"}}}}`, nil},
		"use an API key": {Change{"use", "openrouter", "daniel", ""}, "/accounts use openrouter daniel", `{"openrouter":{"type":"api_key","key":"k"}}`, "", nil},

		"in use":           {Change{"remove", "anthropic", "one", ""}, "", "", "", ErrInUse},
		"another login":    {Change{"remove", "codex2", "old", ""}, "", "", "", ErrDrift},
		"name taken":       {Change{"rename", "anthropic", "one", "two"}, "", "", "", ErrName},
		"gone":             {Change{"rename", "anthropic", "three", "x"}, "", "", "", ErrGone},
		"nothing to save":  {Change{"save", "anthropic", "x", ""}, "", "", "", ErrGone},
		"more than a name": {Change{"rename", "anthropic", "one", "a b"}, "", "", "", ErrChange},
		"a second line":    {Change{"remove", "anthropic\n/x", "one", ""}, "", "", "", ErrChange},
		"action":           {Change{"sync", "anthropic", "one", ""}, "", "", "", ErrChange},
		"stray name":       {Change{"remove", "anthropic", "two", "x"}, "", "", "", ErrChange},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PI_CODING_AGENT_DIR", dir)
			put(t, dir, "auth.json", auth)
			put(t, dir, "accounts.json", saved)
			told := ""
			runAgent = func(_ context.Context, _, at, line string) error {
				if told = line; at != dir {
					t.Fatal("another profile")
				}
				if tc.auth != "" {
					put(t, dir, "auth.json", tc.auth)
				}
				if tc.saved != "" {
					put(t, dir, "accounts.json", tc.saved)
				}
				return nil
			}
			if err := Manage(context.Background(), tc.change); !errors.Is(err, tc.want) || told != tc.line {
				t.Fatalf("got %v after %q, want %v after %q", err, told, tc.want, tc.line)
			}
		})
	}
}
