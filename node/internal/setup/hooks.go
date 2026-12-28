package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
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

var safeCommand = regexp.MustCompile(`^[a-zA-Z0-9/._+:\\-]+$`)
var ownHookCommand = regexp.MustCompile(`(^|[/\\'"])mm(\.exe)?['"]? deliver --harness `)

func shellQuote(s string) string {
	if safeCommand.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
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
	// Marshal sorts map keys, so compare these normalized bytes directly.
	original, _ := json.Marshal(hooks)
	prefix := shellQuote(mm) + " deliver "
	ours := func(h any) bool {
		m, _ := h.(map[string]any)
		cmd, _ := m["command"].(string)
		return strings.HasPrefix(cmd, prefix) || ownHookCommand.MatchString(cmd)
	}
	replaced := false
	// Drop our previous groups, keep every other hook as is.
	for event, groups := range hooks {
		kept := groups[:0]
		for _, g := range groups {
			group, _ := g.(map[string]any)
			list, _ := group["hooks"].([]any)
			rest := slices.DeleteFunc(list, ours)
			if len(rest) != len(list) {
				replaced = true
				if len(rest) == 0 {
					continue
				}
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
		h := map[string]any{"type": "command", "command": prefix + "--harness " + client + " --event " + spec.args, "timeout": spec.timeout}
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
	if hasHooks && bytes.Equal(original, want) {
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
