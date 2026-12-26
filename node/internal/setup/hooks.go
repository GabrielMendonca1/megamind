package setup

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// configureHooks installs the client's delivery hooks. Only hooks whose
// command runs `<mm> deliver` are ours; everything else in the file is kept
// byte for byte.
func (o Options) configureHooks(c client, dry bool) (Result, error) {
	r, err := o.apply(Result{Client: c.name + " hooks", File: c.hooksFile(o)}, c.name, func(before []byte) (change, error) { return editHooks(before, o.Command, c.name, c.hooks) }, dry)
	switch r.Action {
	case "created", "replaced":
		r.Reason = "installed megamind delivery hooks"
		if c.name == "codex" {
			r.Reason += " (Codex asks to review new hooks once at startup)"
		}
	case "unchanged":
		r.Reason = "megamind delivery hooks already installed"
	}
	return r, err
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
	if !blank(before) {
		var err error
		if root, err = openJSON(before); err != nil {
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
	if specs == nil && !replaced { // removing, and none of ours
		return change{data: before}, nil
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
	c := change{replaced: replaced, preview: preview(want)}
	if hasHooks && sameJSON(original, want) {
		c.data = before
		return c, nil
	}
	if blank(before) {
		c.data = newJSON(nil, []byte(`{"hooks":`+string(want)+`}`))
		return c, nil
	}
	style := styleJSON(before, root, "", "")
	if !hasHooks {
		c.data = insertJSON(before, root, style, "hooks", want)
		return c, nil
	}
	c.data = splice(before, member.start, member.end, renderJSON(want, style, indentOf(before, member, style.indent)))
	return c, nil
}
