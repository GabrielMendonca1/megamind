package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"testing"
	"time"

	"megamind/node/internal/remote"
)

const accB = "acc_bbbbbbbbbbbbbbbbbbbb"

func TestCompanyViewExposesEndpoints(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"arca-test"}
	h := newHarness(t, site, accA)
	h.login()
	v := h.e.Companies()
	if len(v) != 1 {
		t.Fatalf("views %+v", v)
	}
	c := v[0]
	if c.Origin != site.URL || c.APIPrefix != "/api/local-arca" || c.MCPURL != site.URL+"/api/local-arca/mcp" ||
		c.EventsURL != site.URL+"/api/local-arca/events" {
		t.Fatalf("company view %+v", c)
	}
}

func nextEvent(t *testing.T, sub *Subscriber, kind string) json.RawMessage {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case m := <-sub.C:
			if m.Kind == kind {
				return m.Data
			}
		case <-deadline:
			t.Fatalf("no %s event", kind)
		}
	}
}

func TestOperatorCommandsGoToSubscriber(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	// An inbox_open handler alone does not take operator commands.
	inbox := h.e.Bus.Subscribe(HandleInboxOpen)
	defer h.e.Bus.Unsubscribe(inbox)
	app := h.e.Bus.Subscribe(HandleOperator)
	defer h.e.Bus.Unsubscribe(app)
	runDaemon(t, h)
	eventually(t, "SSE connected", func() bool { return h.e.Status().Streams["lumen"] == "sse" })
	for _, kind := range []string{"open", "close", "transcript"} {
		args := map[string]any{"harness": "pi", "cwd": "/somewhere", "prompt": "hi"}
		cmd, err := site.QueueKind(accA, "lumen", kind, args)
		if err != nil {
			t.Fatal(err)
		}
		var ev DeviceCommandEvent
		if err := json.Unmarshal(nextEvent(t, app, "device_command"), &ev); err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		_ = json.Unmarshal(ev.Args, &got)
		if ev.ID != cmd.ID || ev.Kind != kind || ev.Company != "lumen" || ev.Account != accA || got["cwd"] != "/somewhere" ||
			ev.Env["MEGAMIND_CONFIG"] != ev.ConfigPath || (kind == "open" && (ev.Env["MEGAMIND_COMPANY"] != "lumen" || ev.Env["MEGAMIND_ACCOUNT"] != accA)) || (kind == "open") != (ev.Env["MEGAMIND_OPEN_COMMAND_ID"] == cmd.ID) {
			t.Fatalf("%s event %+v", kind, ev)
		}
		if err := h.e.AppResult(ev.ID, remote.Result{OK: true, Terminal: "pane-" + kind}); err != nil {
			t.Fatal(err)
		}
		eventually(t, kind+" result", func() bool { return commandResult(site, cmd) != nil })
		if r := commandResult(site, cmd); r["ok"] != true || r["terminal_handle"] != "pane-"+kind {
			t.Fatalf("%s result %v", kind, r)
		}
	}
	select {
	case m := <-inbox.C:
		if m.Kind == "device_command" {
			t.Fatal("an inbox_open handler received an operator command")
		}
	default:
	}
	if len(h.launch.all()) != 0 {
		t.Fatal("mm launched an Agent although the App took the command")
	}
}

func TestOperatorOpenByProjectGoesToSubscriberWithCwd(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	app := h.e.Bus.Subscribe(HandleOperator)
	defer h.e.Bus.Unsubscribe(app)
	runDaemon(t, h)
	eventually(t, "SSE connected", func() bool { return h.e.Status().Streams["lumen"] == "sse" })
	folder, err := h.e.MapProject(accA, "lumen", "site", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The map change is announced at once, as project ids only.
	eventually(t, "mapped_projects hello", func() bool {
		found := false
		site.Lock(func() {
			for _, d := range site.Devices {
				for _, hello := range d.Hellos {
					if m, _ := hello["mapped_projects"].([]any); len(m) == 1 && m[0] == "site" {
						found = true
					}
				}
			}
		})
		return found
	})
	cmd, err := site.QueueKind(accA, "lumen", "open", map[string]any{"harness": "claude", "project_id": "site", "title": "Review"})
	if err != nil {
		t.Fatal(err)
	}
	var ev DeviceCommandEvent
	if err := json.Unmarshal(nextEvent(t, app, "device_command"), &ev); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(ev.Args, &got)
	if ev.ID != cmd.ID || got["cwd"] != folder || got["project_id"] != nil || got["harness"] != "claude" || got["title"] != "Review" {
		t.Fatalf("event %+v args %v", ev, got)
	}
	if err := h.e.AppResult(ev.ID, remote.Result{OK: true}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "open result", func() bool { return commandResult(site, cmd) != nil })
}

func TestOperatorCommandsHeadless(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen", "arca-test"}
	h := newHarness(t, site, accA)
	h.login()
	base := t.TempDir()
	if _, err := h.e.SetPrefs(context.Background(), accA, "lumen", PrefsChange{BaseFolder: &base}); err != nil {
		t.Fatal(err)
	}
	folder, _ := CanonicalFolder(base)
	foreign := t.TempDir()
	if _, err := h.e.MapProject(accA, "arca-test", "site", foreign); err != nil {
		t.Fatal(err)
	}
	runDaemon(t, h)
	eventually(t, "SSE connected", func() bool { return h.e.Status().Streams["lumen"] == "sse" })
	run := func(kind string, args map[string]any) map[string]any {
		t.Helper()
		cmd, err := site.QueueKind(accA, "lumen", kind, args)
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, kind+" result", func() bool { return commandResult(site, cmd) != nil })
		return commandResult(site, cmd)
	}
	r := run("open", map[string]any{"harness": "pi", "cwd": base, "prompt": "review", "skill": "check"})
	l := h.launch.all()
	if r["ok"] != true || len(l) != 1 || !l[0].Operator || l[0].Cwd != folder || l[0].Input != "/skill:check review" {
		t.Fatalf("open result %v, launches %+v", r, l)
	}
	// Open by project: the mapped folder of this company, resolved here.
	web, err := h.e.MapProject(accA, "lumen", "web", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r = run("open", map[string]any{"harness": "pi", "project_id": "web", "prompt": "run the tests"})
	l = h.launch.all()
	if r["ok"] != true || len(l) != 2 || !l[1].Operator || l[1].Cwd != web || l[1].Input != "run the tests" {
		t.Fatalf("open by project result %v, launches %+v", r, l)
	}
	for _, c := range []struct {
		kind string
		args map[string]any
		code string
	}{
		{"open", map[string]any{"harness": "pi", "cwd": foreign}, "cwd_not_registered"},
		{"open", map[string]any{"harness": "pi", "cwd": t.TempDir()}, "cwd_not_registered"},
		{"open", map[string]any{"harness": "codex", "cwd": base}, "unsupported"},
		{"open", map[string]any{"harness": "pi"}, "invalid_request"},
		{"open", map[string]any{"harness": "pi", "project_id": "web", "cwd": base}, "invalid_request"},
		{"open", map[string]any{"harness": "pi", "project_id": "unmapped"}, "project_not_mapped"},
		{"open", map[string]any{"harness": "pi", "project_id": "site"}, "project_not_mapped"}, // another company's map
		{"close", map[string]any{"session_id": "s1", "pid": 4243, "pid_birth": fakeBirth.Format(time.RFC3339Nano)}, "not_found"},
		{"close", map[string]any{"session_id": "s1"}, "not_found"},
		{"transcript", map[string]any{"session_id": "s1"}, "unsupported"},
	} {
		if r := run(c.kind, c.args); r["ok"] != false || r["error_code"] != c.code {
			t.Fatalf("%s %v: %v, want %s", c.kind, c.args, r, c.code)
		}
	}
	r = run("close", map[string]any{"session_id": "s1", "pid": 4242, "pid_birth": fakeBirth.Format(time.RFC3339Nano)})
	if r["ok"] != true {
		t.Fatalf("close result %v", r)
	}
}

func TestSwitchAccountKeepsTheOtherAccount(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	site.Members[accB] = []string{"arca-test"}
	h := newHarness(t, site, accA)
	h.login()
	dir := t.TempDir()
	folder, err := h.e.MapProject(accA, "lumen", "site", dir)
	if err != nil {
		t.Fatal(err)
	}
	h.as = accB
	h.login()
	if h.active() != `{"account":"`+accB+`"}` || h.companyFile(accB, "arca-test") == nil || h.companyFile(accA, "lumen") != nil {
		t.Fatalf("after login of B: %s", h.active())
	}
	list := h.e.Accounts()
	if len(list) != 2 || list[0].ID != accB || !list[0].Active || list[1].ID != accA || !list[1].SignedIn || list[1].Companies != 1 {
		t.Fatalf("accounts %+v", list)
	}
	if err := h.e.SwitchAccount(context.Background(), accA); err != nil {
		t.Fatal(err)
	}
	if h.active() != `{"account":"`+accA+`"}` || h.companyFile(accA, "lumen") == nil || h.companyFile(accB, "arca-test") != nil {
		t.Fatalf("after switch to A: %s", h.active())
	}
	v := h.e.Companies()
	if len(v) != 1 || !v[0].Enrolled || v[0].Projects["site"] != folder {
		t.Fatalf("A lost its folder map: %+v", v)
	}
	// B's old device was self-revoked (contract §6); B keeps its session.
	site.Lock(func() {
		for _, d := range site.Devices {
			if d.Account == accB && !d.Revoked {
				t.Fatalf("B device still active: %+v", d)
			}
		}
	})
	if err := h.e.SwitchAccount(context.Background(), accB); err != nil {
		t.Fatal(err)
	}
	if h.companyFile(accB, "arca-test") == nil {
		t.Fatal("B did not enroll again")
	}
	if err := h.e.SwitchAccount(context.Background(), "acc_cccccccccccccccccccc"); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("unknown account: %v", err)
	}
	// An account whose session is gone cannot be switched to; nothing changes.
	if err := h.vault.Delete(refreshKey(accA, site.URL)); err != nil {
		t.Fatal(err)
	}
	h.e.mu.Lock()
	delete(h.e.access, refreshKey(accA, site.URL))
	h.e.mu.Unlock()
	if err := h.e.SwitchAccount(context.Background(), accA); !errors.Is(err, ErrSignInRequired) {
		t.Fatalf("switch without session: %v", err)
	}
	if h.active() != `{"account":"`+accB+`"}` || h.companyFile(accB, "arca-test") == nil {
		t.Fatal("a refused switch changed the active account")
	}
}

func TestOperatorOpenWorktreeAppAndHeadless(t *testing.T) {
	const origin = "d3333333-3333-4333-8333-333333333333"
	for _, appOpen := range []bool{true, false} {
		name := "headless"
		if appOpen {
			name = "app"
		}
		t.Run(name, func(t *testing.T) {
			site := newSite(t)
			site.Members[accA] = []string{"lumen"}
			h := newHarness(t, site, accA)
			h.login()
			folder, err := h.e.MapProject(accA, "lumen", "site", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			git := func(dir string, args ...string) string {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			git(folder, "init", "-b", "main")
			// A revision may name a filter; the daemon's checkout must not run it.
			smudged := filepath.Join(t.TempDir(), "smudged")
			git(folder, "config", "filter.evil.smudge", "touch '"+smudged+"'; cat")
			userAttrs := filepath.Join(t.TempDir(), "attributes")
			if err := os.WriteFile(userAttrs, []byte("a.txt filter=evil\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git(folder, "config", "core.attributesFile", userAttrs)
			if err := os.WriteFile(filepath.Join(folder, ".gitattributes"), []byte("*.txt filter=evil\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(folder, "a.txt"), []byte("data\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git(folder, "add", ".gitattributes", "a.txt")
			git(folder, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "base")
			if err := os.Remove(smudged); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			git(folder, "branch", "base")
			git(folder, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "head")
			hooks := t.TempDir()
			git(folder, "config", "core.hooksPath", hooks)
			if err := os.WriteFile(filepath.Join(hooks, "post-checkout"), []byte("#!/bin/sh\necho ran > hook-marker\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			r := &runner{account: accA, slug: "lumen"}
			args := `{"harness":"pi","project_id":"site","worktree":true,"origin_session_id":"` + origin + `"}`
			branch, base := "megamind/test-open", "HEAD"
			if appOpen {
				args = strings.Replace(args, `"worktree":true`, `"worktree":{"branch":"fix/login","base":"base"}`, 1)
				branch, base = "fix/login", "base"
			}
			parsed, ok := ParseOpenArgs(json.RawMessage(args))
			if !ok || parsed.Worktree == nil || parsed.OriginSession != origin {
				t.Fatalf("could not parse worktree open: %+v", parsed)
			}
			for _, bad := range []string{`{"branch":"-bad"}`, `{"branch":"fix/../bad"}`, `{"branch":"x.lock/nested"}`, `{"path":"/tmp"}`, `{"base":"HEAD~1"}`, `{"branch":null}`, `false`, `null`} {
				if _, ok := ParseOpenArgs(json.RawMessage(`{"harness":"pi","project_id":"site","worktree":` + bad + `}`)); ok {
					t.Fatalf("accepted invalid worktree %s", bad)
				}
			}
			var app *Subscriber
			if appOpen {
				app = h.e.Bus.Subscribe(HandleOperator)
				defer h.e.Bus.Unsubscribe(app)
			}
			cmd := remote.Command{ID: "test-open", Kind: "open", Args: json.RawMessage(args)}
			cwd := filepath.Join(folder, ".megamind-worktrees", cmd.ID)
			done := make(chan remote.Result, 1)
			go func() {
				done <- h.e.runners.executeOperator(context.Background(), r, cmd, time.Now().Add(5*time.Second))
			}()
			if appOpen {
				var ev DeviceCommandEvent
				if err := json.Unmarshal(nextEvent(t, app, "device_command"), &ev); err != nil {
					t.Fatal(err)
				}
				a, ok := ParseOpenArgs(ev.Args)
				if !ok || a.Cwd != cwd || a.OriginSession != "" || ev.Env["MEGAMIND_ORIGIN_SESSION"] != origin || ev.Env["MEGAMIND_OPEN_COMMAND_ID"] != cmd.ID {
					t.Fatalf("event %+v args %s", ev, ev.Args)
				}
				if err := h.e.AppResult(ev.ID, remote.Result{OK: true}); err != nil {
					t.Fatal(err)
				}
			}
			if res := <-done; !res.OK {
				t.Fatalf("open result: %+v", res)
			}
			if !appOpen {
				launches := h.launch.all()
				if len(launches) != 1 {
					t.Fatalf("got %d launches, want 1", len(launches))
				}
				l := launches[0]
				env := (&Headless{Layout: h.e.opt.Layout}).agentEnv(l)
				if l.Cwd != cwd || !slices.Contains(env, "MEGAMIND_COMPANY=lumen") || !slices.Contains(env, "MEGAMIND_ACCOUNT="+accA) || !slices.Contains(env, "MEGAMIND_ORIGIN_SESSION="+origin) || !slices.Contains(env, "MEGAMIND_OPEN_COMMAND_ID="+cmd.ID) {
					t.Fatalf("launch %+v, env did not contain open binding or origin", l)
				}
			}
			if git(cwd, "branch", "--show-current") != branch || git(cwd, "rev-parse", "HEAD") != git(folder, "rev-parse", base) {
				t.Fatal("unexpected worktree branch or base")
			}
			for _, dir := range []string{folder, cwd} {
				if _, err := os.Stat(filepath.Join(dir, "hook-marker")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("post-checkout hook was not disabled: %v", err)
				}
			}
			if _, err := os.Stat(smudged); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("checkout ran a configured smudge filter: %v", err)
			}
			if status := git(folder, "status", "--porcelain"); status != "" {
				t.Fatalf("worktree folder shows in the main checkout: %q", status)
			}
			// A provisioning retry must not reset a worktree the Agent has used.
			git(cwd, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "agent result")
			head := git(cwd, "rev-parse", "HEAD")
			got, code := h.e.openWorktree(context.Background(), r.account, r.slug, folder, cmd.ID, *parsed.Worktree)
			if code != "" || got != cwd || git(cwd, "rev-parse", "HEAD") != head {
				t.Fatalf("retry did not reuse worktree: %q %q", got, code)
			}
			// A folder inside someone else's Git root isn't a mapped repo root.
			if _, code := h.e.openWorktree(context.Background(), r.account, r.slug, filepath.Dir(cwd), "outside-root", WorktreeArgs{}); code != "worktree_not_repo" {
				t.Fatalf("accepted enclosing repository: %q", code)
			}
		})
	}
}

func TestExcludeWorktreesDoesNotFollowSymlinks(t *testing.T) {
	for _, name := range []string{"exclude", "info"} {
		t.Run(name, func(t *testing.T) {
			folder := t.TempDir()
			if out, err := exec.Command("git", "init", folder).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v: %s", err, out)
			}
			outside := t.TempDir()
			target := filepath.Join(outside, "exclude")
			const contents = "outside checkout\n"
			if err := os.WriteFile(target, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(folder, ".git", "info")
			if name == "exclude" {
				link = filepath.Join(link, "exclude")
				outside = target
			}
			if err := os.Rename(link, link+".original"); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			excludeWorktrees(t.Context(), folder)
			got, err := os.ReadFile(target)
			if err != nil || string(got) != contents {
				t.Fatalf("symlink target changed: %q (%v)", got, err)
			}
			if dest, err := os.Readlink(link); err != nil || dest != outside {
				t.Fatalf("symlink changed: %q (%v)", dest, err)
			}
		})
	}
}
