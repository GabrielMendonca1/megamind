package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"
)

// Delivery hooks (§10): each client gets what arrives for its session into
// the live session by the means it offers, through `mm deliver`.
//
//	Claude Code  ~/.claude/settings.json  SessionStart, UserPromptSubmit and
//	             Stop add context; a background asyncRewake waiter wakes an
//	             idle session when something arrives.
//	Codex        $CODEX_HOME/hooks.json    SessionStart, UserPromptSubmit and
//	             Stop (Codex has no background wake; see the docs).
//	Gemini CLI   ~/.gemini/settings.json   SessionStart, BeforeAgent, AfterAgent.
//	Antigravity  none: it offers no hook that can inject; pull path only.
//	Muse Code    $XDG_CONFIG_HOME/muse/settings.json (else ~/.config/muse):
//	             SessionStart, UserPromptSubmit and Stop with Codex-style
//	             JSON output; not on Windows (Muse runs hooks in PowerShell).
//
// Only hooks whose command runs `<mm> deliver` are ours; everything else in
// the file is kept byte for byte.

type hookSpec struct {
	event   string
	args    string
	timeout int
	rewake  bool
}

func hookPlan(client string) (file string, specs []hookSpec) {
	switch client {
	case "claude-code":
		return "claude", []hookSpec{
			{"SessionStart", "start", 15, false}, {"SessionStart", "wait", 43200, true},
			{"UserPromptSubmit", "prompt", 15, false},
			{"Stop", "stop", 15, false}, {"Stop", "wait", 43200, true},
		}
	case "codex":
		return "codex", []hookSpec{{"SessionStart", "start", 15, false}, {"UserPromptSubmit", "prompt", 15, false}, {"Stop", "stop", 15, false}}
	case "gemini":
		return "gemini", []hookSpec{{"SessionStart", "start", 15, false}, {"BeforeAgent", "prompt", 15, false}, {"AfterAgent", "stop", 15, false}}
	case "muse":
		if runtime.GOOS == "windows" {
			return "", nil
		}
		return "muse", []hookSpec{{"SessionStart", "start", 15, false}, {"UserPromptSubmit", "prompt", 15, false}, {"Stop", "stop", 15, false}}
	}
	return "", nil
}

func (o Options) configureHooks(client string, dry bool) (Result, bool, error) {
	kind, specs := hookPlan(client)
	if kind == "" {
		return Result{}, false, nil
	}
	r := Result{Client: client + " hooks", Action: "skipped"}
	switch kind {
	case "claude":
		r.File = filepath.Join(o.Home, ".claude", "settings.json")
	case "codex":
		dir := o.CodexHome
		if dir == "" {
			dir = filepath.Join(o.Home, ".codex")
		}
		r.File = filepath.Join(dir, "hooks.json")
	case "gemini":
		r.File = filepath.Join(o.Home, ".gemini", "settings.json")
	case "muse":
		r.File = o.museSettings()
	}
	res, err := o.apply(r, client, func(before []byte) (change, error) { return editHooks(before, o.Command, client, specs) }, dry)
	if res.Action == "created" || res.Action == "replaced" {
		res.Reason = "installed megamind delivery hooks"
		if client == "codex" {
			res.Reason += " (Codex asks to review new hooks once at startup)"
		}
	} else if res.Action == "unchanged" {
		res.Reason = "megamind delivery hooks already installed"
	}
	return res, true, err
}

func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+:\\", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var ownHookCommand = regexp.MustCompile(`(^|[/\\'"])mm(\.exe)?['"]? deliver --harness `)

func ownHook(command, mm string) bool {
	return strings.HasPrefix(command, shellQuote(mm)+" deliver ") || ownHookCommand.MatchString(command)
}

func editHooks(before []byte, mm, client string, specs []hookSpec) (change, error) {
	var hooks map[string][]any
	var root jsonObject
	var member jsonMember
	hasHooks := false
	trimmed := len(bytes.TrimSpace(before)) == 0
	if !trimmed {
		if !utf8.Valid(before) || !json.Valid(before) {
			return change{}, errors.New("invalid JSON")
		}
		var err error
		if root, err = scanObject(before, 0); err != nil {
			return change{}, err
		}
		if member, hasHooks = root.members["hooks"]; hasHooks {
			if err := json.Unmarshal(before[member.start:member.end], &hooks); err != nil {
				return change{}, errors.New("hooks is not an object of arrays")
			}
		}
	}
	if hooks == nil {
		hooks = map[string][]any{}
	}
	original, _ := json.Marshal(hooks)
	replaced := false
	// Drop our previous groups, keep every other hook as is.
	for event, groups := range hooks {
		kept := groups[:0]
		for _, g := range groups {
			group, _ := g.(map[string]any)
			list, _ := group["hooks"].([]any)
			var rest []any
			for _, h := range list {
				m, _ := h.(map[string]any)
				if cmd, _ := m["command"].(string); ownHook(cmd, mm) {
					replaced = true
					continue
				}
				rest = append(rest, h)
			}
			if len(list) > 0 && len(rest) == 0 {
				continue
			}
			if len(rest) != len(list) {
				group["hooks"] = rest
			}
			kept = append(kept, g)
		}
		if len(kept) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = kept
		}
	}
	for _, spec := range specs {
		h := map[string]any{"type": "command", "command": shellQuote(mm) + " deliver --harness " + client + " --event " + spec.args, "timeout": spec.timeout}
		if client == "gemini" {
			h["name"] = "megamind-" + spec.args
		}
		if spec.rewake {
			h["asyncRewake"] = true
		}
		hooks[spec.event] = append(hooks[spec.event], map[string]any{"hooks": []any{h}})
	}
	want, err := json.Marshal(hooks)
	if err != nil {
		return change{}, err
	}
	c := change{replaced: replaced, preview: string(renderJSON(want, jsonStyle{multiline: true, indent: "  "}, ""))}
	var a, b any
	_ = json.Unmarshal(original, &a)
	_ = json.Unmarshal(want, &b)
	if hasHooks && reflect.DeepEqual(a, b) {
		c.data = before
		return c, nil
	}
	if trimmed {
		c.data = append(renderJSON(append(append([]byte(`{"hooks":`), want...), '}'), jsonStyle{multiline: true, indent: "  ", nl: "\n"}, ""), '\n')
		return c, nil
	}
	rootStyle := styleJSON(before, root, "", "")
	if !hasHooks {
		c.data = insertJSON(before, root, rootStyle, "hooks", want)
		return c, nil
	}
	base, ok := lineIndent(before, member.key)
	if !ok {
		base = rootStyle.indent
	}
	c.data = splice(before, member.start, member.end, renderJSON(want, rootStyle, base))
	return c, nil
}
