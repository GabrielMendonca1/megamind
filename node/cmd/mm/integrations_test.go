package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"megamind/node/internal/remote"
)

func integrationHome(t *testing.T) string {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MEGAMIND_HOME", filepath.Join(home, "state"))
	t.Setenv("CODEX_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("PATH", "") // no client binaries: only folders count
	return home
}

func listJSON(t *testing.T) map[string]integrationItem {
	t.Helper()
	var out bytes.Buffer
	if err := run([]string{"integrations", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var list integrationList
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if list.Version != 1 {
		t.Fatalf("version %d", list.Version)
	}
	var names []string
	items := map[string]integrationItem{}
	for _, it := range list.Integrations {
		names = append(names, it.Name)
		items[it.Name] = it
		if it.Title == "" || it.Summary == "" || it.Details == nil || it.Actions == nil {
			t.Fatalf("incomplete item %+v", it)
		}
	}
	if strings.Join(names, ",") != "agents,claude-code,codex,gemini,antigravity,muse,pi" {
		t.Fatalf("order %v", names)
	}
	return items
}

func TestIntegrationsConnectDisconnectCodex(t *testing.T) {
	home := integrationHome(t)
	items := listJSON(t)
	if items["codex"].State != "unavailable" || len(items["codex"].Actions) != 0 {
		t.Fatalf("codex without folder: %+v", items["codex"])
	}
	if items["agents"].State != "unavailable" || items["agents"].URL != "" {
		t.Fatalf("agents without the daemon: %+v", items["agents"])
	}
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := listJSON(t)["codex"]; got.State != "not_connected" || !slices.Equal(got.Actions, []string{"connect"}) {
		t.Fatalf("codex folder only: %+v", got)
	}
	var out bytes.Buffer
	if err := run([]string{"integrations", "connect", "codex", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var res integrationResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || res.Version != 1 || res.Name != "codex" || res.State != "connected" || res.Message == "" {
		t.Fatalf("connect: %v %s", err, out.String())
	}
	if got := listJSON(t)["codex"]; got.State != "connected" || !slices.Equal(got.Actions, []string{"disconnect"}) {
		t.Fatalf("after connect: %+v", got)
	}
	// Connecting again changes nothing.
	out.Reset()
	if err := run([]string{"integrations", "connect", "codex"}, &out); err != nil || !strings.Contains(out.String(), "Já conectado") {
		t.Fatalf("again: %v %s", err, out.String())
	}
	out.Reset()
	if err := run([]string{"integrations", "disconnect", "codex", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || res.State != "not_connected" {
		t.Fatalf("disconnect: %v %s", err, out.String())
	}
	cfg, _ := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	hooks, _ := os.ReadFile(filepath.Join(home, ".codex", "hooks.json"))
	if strings.Contains(string(cfg), "megamind") || strings.Contains(string(hooks), "deliver") {
		t.Fatalf("left behind:\n%s\n%s", cfg, hooks)
	}
}

// The 0.3 form still works: --install connects.
func TestIntegrationsOlderForms(t *testing.T) {
	home := integrationHome(t)
	var out bytes.Buffer
	if err := run([]string{"integrations", "muse", "--install"}, &out); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(home, ".config", "muse", "settings.json")); !strings.Contains(string(data), "megamind") {
		t.Fatalf("muse not configured:\n%s", data)
	}
	out.Reset()
	if err := run([]string{"integrations", "muse"}, &out); err != nil || !strings.Contains(out.String(), "conectado") {
		t.Fatalf("show one: %v %s", err, out.String())
	}
	for _, bad := range [][]string{{"integrations", "connect"}, {"integrations", "connect", "nope"}, {"integrations", "connect", "codex", "--install"}, {"integrations", "x", "y"}} {
		if err := run(bad, &out); err == nil {
			t.Fatalf("%v accepted", bad)
		}
	}
}

func TestIntegrationsJSONErrorExitsNonZero(t *testing.T) {
	integrationHome(t)
	var out bytes.Buffer
	err := run([]string{"integrations", "disconnect", "duet", "--json"}, &out)
	var res integrationResult
	if err == nil || json.Unmarshal(out.Bytes(), &res) != nil || res.State != "error" || res.Message == "" {
		t.Fatalf("%v %s", err, out.String())
	}
}

func TestAgentItems(t *testing.T) {
	list := remote.AgentList{Address: "https://mega.example/mcp", Agents: []remote.Agent{
		{ID: "-one", Name: "Claude", Domain: "claude.ai", Alias: "duet", Connected: "2026-12-23T12:00:00.000Z", Companies: []string{"Omni", "ARCA"}, Personal: true},
		{ID: "two", Name: "Muse", Domain: "muse.example", Companies: []string{"Omni"}, Machines: []string{"vms"}},
		{ID: "acme.x", Name: "muse", Companies: nil},
	}}
	items := agentItems(list, nil)
	if len(items) != 4 || items[0].State != "connected" || items[0].URL != list.Address || items[0].Summary != "3 conectado(s): Claude, Muse e muse." || !slices.Equal(items[0].Actions, []string{"connect"}) {
		t.Fatalf("%+v", items)
	}
	if it := items[1]; it.Name != "agent--one" || it.Summary != "Age como você em Omni, ARCA e suas sessões pessoais." || !strings.Contains(it.Details[0], "claude.ai") || !slices.Equal(it.Actions, []string{"disconnect"}) {
		t.Fatalf("%+v", it)
	}
	if it := items[2]; it.Summary != "Age como você em Omni e máquinas das empresas." {
		t.Fatalf("%+v", it)
	}
	if items[3].State != "partial" || !strings.Contains(items[3].Details[0], "um programa em um computador seu") {
		t.Fatalf("%+v", items[3])
	}
	if none := agentItems(remote.AgentList{Address: "x"}, nil); len(none) != 1 || none[0].State != "not_connected" {
		t.Fatalf("%+v", none)
	}
	if it := agentItems(remote.AgentList{}, errors.New("x")); it[0].State != "unavailable" || len(it[0].Actions) != 0 {
		t.Fatalf("%+v", it)
	}
	for name, want := range map[string]string{"duet": "-one", "claude": "-one", "agent--one": "-one", "two": "two", "agent-two": "two", "agent-acme.x": "acme.x", "dots": "", "agents": ""} {
		found, err := agentsNamed(list.Agents, name)
		if err != nil || (len(found) == 0) != (want == "") || want != "" && (len(found) != 1 || found[0].ID != want) {
			t.Errorf("%s: %+v %v", name, found, err)
		}
	}
	if _, err := agentsNamed(list.Agents, "muse"); err == nil || !strings.Contains(err.Error(), "agent-two, agent-acme.x") {
		t.Errorf("two with one name: %v", err)
	}
}
