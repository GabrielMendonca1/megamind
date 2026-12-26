package setup

import (
	"path/filepath"
	"runtime"
	"slices"
)

// client is what setup writes for one program: its MCP entry and its delivery
// hooks, each in a file of that program.
type client struct {
	name string
	// file has the MCP servers, hooksFile the hooks (nil: no hook that can
	// give a session what arrives).
	file      func(Options) string
	edit      func(before []byte, command string) (change, error)
	remove    func(before []byte) (change, error)
	hooksFile func(Options) string
	hooks     []hookSpec
}

type hookSpec struct {
	event   string
	args    string
	timeout int
	rewake  bool
}

// Delivery hooks (§10): each client gets what arrives for its session into
// the live session by the means it offers, through `mm deliver`. Claude Code
// also has a background asyncRewake waiter, which wakes an idle session when
// something arrives. Codex has no background wake (see the docs). Antigravity
// offers no hook that can inject: pull path only.
var clients = []client{
	{name: "claude-code",
		file:      home(".claude.json"),
		edit:      jsonServer("mcpServers", claudeEntry),
		remove:    withoutServer("mcpServers"),
		hooksFile: home(".claude", "settings.json"),
		hooks: []hookSpec{
			{"SessionStart", "start", 15, false}, {"SessionStart", "wait", 43200, true},
			{"UserPromptSubmit", "prompt", 15, false},
			{"Stop", "stop", 15, false}, {"Stop", "wait", 43200, true},
		}},
	{name: "codex",
		file:      func(o Options) string { return filepath.Join(o.codexDir(), "config.toml") },
		edit:      editTOML,
		remove:    removeTOML,
		hooksFile: func(o Options) string { return filepath.Join(o.codexDir(), "hooks.json") },
		hooks:     []hookSpec{{"SessionStart", "start", 15, false}, {"UserPromptSubmit", "prompt", 15, false}, {"Stop", "stop", 15, false}}},
	{name: "gemini",
		file:      home(".gemini", "settings.json"),
		edit:      jsonServer("mcpServers", plainEntry("gemini")),
		remove:    withoutServer("mcpServers"),
		hooksFile: home(".gemini", "settings.json"),
		hooks:     []hookSpec{{"SessionStart", "start", 15, false}, {"BeforeAgent", "prompt", 15, false}, {"AfterAgent", "stop", 15, false}}},
	{name: "antigravity",
		file:   home(".gemini", "antigravity", "mcp_config.json"),
		edit:   jsonServer("mcpServers", plainEntry("antigravity")),
		remove: withoutServer("mcpServers")},
	{name: "muse",
		file:      Options.museSettings,
		edit:      editMuse,
		remove:    withoutServer("mcp_servers"),
		hooksFile: museHooksFile(),
		hooks:     []hookSpec{{"SessionStart", "start", 15, false}, {"UserPromptSubmit", "prompt", 15, false}, {"Stop", "stop", 15, false}}},
	// The Agent finds mm by itself, through api.json.
	{name: "pi"},
}

func clientNamed(name string) (client, bool) {
	i := slices.IndexFunc(clients, func(c client) bool { return c.name == name })
	if i < 0 {
		return client{}, false
	}
	return clients[i], true
}

func home(path ...string) func(Options) string {
	return func(o Options) string { return filepath.Join(append([]string{o.Home}, path...)...) }
}

func (o Options) codexDir() string {
	if o.CodexHome != "" {
		return o.CodexHome
	}
	return filepath.Join(o.Home, ".codex")
}

// museSettings is Muse Code's settings.json (MCP servers and hooks).
func (o Options) museSettings() string {
	dir := o.MuseConfig
	if dir == "" {
		dir = filepath.Join(o.Home, ".config", "muse")
	}
	return filepath.Join(dir, "settings.json")
}

// Muse runs hooks in PowerShell on Windows: none there.
func museHooksFile() func(Options) string {
	if runtime.GOOS == "windows" {
		return nil
	}
	return Options.museSettings
}
