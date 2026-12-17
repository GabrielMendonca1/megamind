package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"
	"unicode/utf8"
)

// Remove takes mm out of one client: the megamind MCP entry and the
// delivery hooks whose command runs `mm deliver`. Everything else in each
// file is kept byte for byte; a changed file is backed up first.
func (o Options) Remove(client string) ([]Result, error) {
	if !knownClient(client) || client == "all" {
		return nil, fmt.Errorf("unknown setup client %q", client)
	}
	if o.FS == nil {
		o.FS = OSFS{}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if client == "pi" {
		return []Result{{Client: client, File: o.APIFile, Action: "unchanged", Reason: "the Agent finds mm by itself"}}, nil
	}
	r := Result{Client: client, Action: "skipped", File: o.configFile(client)}
	var results []Result
	var errs []error
	edit := func(before []byte) (change, error) {
		switch client {
		case "codex":
			return editTOMLEntry(before, "", true)
		case "muse":
			return removeJSONServer(before, "mcp_servers")
		}
		return removeJSONServer(before, "mcpServers")
	}
	res, err := o.apply(r, client, edit, false)
	results = append(results, removed(res))
	if err != nil {
		errs = append(errs, err)
	}
	if kind, _ := hookPlan(client); kind != "" {
		h := Result{Client: client + " hooks", Action: "skipped", File: o.hooksFile(kind)}
		res, err := o.apply(h, client, func(before []byte) (change, error) { return editHooks(before, o.Command, client, nil) }, false)
		results = append(results, removed(res))
		if err != nil {
			errs = append(errs, err)
		}
	}
	return results, errors.Join(errs...)
}

func removed(r Result) Result {
	switch r.Action {
	case "created", "replaced":
		r.Action, r.Reason = "removed", "removed the megamind entry"
	case "unchanged":
		r.Reason = "megamind not configured"
	}
	return r
}

func knownClient(client string) bool {
	for _, name := range clients {
		if name == client {
			return true
		}
	}
	return false
}

// removeJSONServer drops <servers>.megamind from a JSON settings file.
func removeJSONServer(before []byte, servers string) (change, error) {
	if len(bytes.TrimSpace(before)) == 0 {
		return change{data: before}, nil
	}
	if !utf8.Valid(before) || !json.Valid(before) {
		return change{}, errors.New("invalid JSON")
	}
	root, err := scanObject(before, 0)
	if err != nil {
		return change{}, err
	}
	m, ok := root.members[servers]
	if !ok {
		return change{data: before}, nil
	}
	list, err := scanObject(before[m.start:m.end], m.start)
	if err != nil {
		return change{data: before}, nil // not an object: nothing of ours
	}
	if _, ok := list.members["megamind"]; !ok {
		return change{data: before}, nil
	}
	return change{data: removeJSONMember(before, list, "megamind"), replaced: true}, nil
}

// removeJSONMember cuts one member with its separator, keeping the layout
// of the others.
func removeJSONMember(data []byte, o jsonObject, name string) []byte {
	m := o.members[name]
	var prev, next *jsonMember
	for key, other := range o.members {
		if key == name {
			continue
		}
		if other.end <= m.key && (prev == nil || other.end > prev.end) {
			prev = &other
		}
		if other.key >= m.end && (next == nil || other.key < next.key) {
			next = &other
		}
	}
	switch {
	case prev != nil:
		return splice(data, prev.end, m.end, nil)
	case next != nil:
		return splice(data, m.key, next.key, nil)
	default:
		return splice(data, o.open, jsonSpace(data, m.end), nil)
	}
}

func (o Options) configFile(client string) string {
	switch client {
	case "claude-code":
		return filepath.Join(o.Home, ".claude.json")
	case "codex":
		return filepath.Join(o.codexDir(), "config.toml")
	case "gemini":
		return filepath.Join(o.Home, ".gemini", "settings.json")
	case "antigravity":
		return filepath.Join(o.Home, ".gemini", "antigravity", "mcp_config.json")
	case "muse":
		return o.museSettings()
	}
	return ""
}

func (o Options) hooksFile(kind string) string {
	switch kind {
	case "claude":
		return filepath.Join(o.Home, ".claude", "settings.json")
	case "codex":
		return filepath.Join(o.codexDir(), "hooks.json")
	case "gemini":
		return filepath.Join(o.Home, ".gemini", "settings.json")
	case "muse":
		return o.museSettings()
	}
	return ""
}

func (o Options) codexDir() string {
	if o.CodexHome != "" {
		return o.CodexHome
	}
	return filepath.Join(o.Home, ".codex")
}
