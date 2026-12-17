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

	"megamind/node/internal/engine"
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
	if strings.Join(names, ",") != "duet,claude-code,codex,gemini,antigravity,muse,pi" {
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
	if items["duet"].State != "unavailable" || items["duet"].URL != engine.DuetConnector {
		t.Fatalf("duet without daemon: %+v", items["duet"])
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

func TestDuetItemStates(t *testing.T) {
	co := func(name, state string) engine.DuetCompany {
		return engine.DuetCompany{Company: strings.ToLower(name), Name: name, State: state}
	}
	for _, tc := range []struct {
		st      engine.DuetStatus
		state   string
		actions []string
	}{
		{engine.DuetStatus{Companies: []engine.DuetCompany{co("Omni", "connected"), co("ARCA", "connected")}, Account: "connected"}, "connected", []string{"disconnect"}},
		{engine.DuetStatus{Companies: []engine.DuetCompany{co("Omni", "connected"), co("ARCA", "connected")}, Account: "unknown"}, "connected", []string{"disconnect"}},
		{engine.DuetStatus{Companies: []engine.DuetCompany{co("Omni", "connected"), co("ARCA", "not_connected")}, Account: "connected"}, "partial", []string{"connect", "disconnect"}},
		{engine.DuetStatus{Companies: []engine.DuetCompany{co("Omni", "not_connected")}, Account: "not_connected"}, "not_connected", []string{"connect"}},
		{engine.DuetStatus{Companies: []engine.DuetCompany{}, Account: "unknown"}, "not_connected", []string{"connect"}},
	} {
		it := duetItemFrom(tc.st, nil)
		if it.State != tc.state || !slices.Equal(it.Actions, tc.actions) || it.URL == "" {
			t.Fatalf("%+v -> %+v", tc.st, it)
		}
	}
	if it := duetItemFrom(engine.DuetStatus{}, errors.New("x")); it.State != "unavailable" || len(it.Actions) != 0 {
		t.Fatalf("error -> %+v", it)
	}
	it := duetItemFrom(engine.DuetStatus{Companies: []engine.DuetCompany{co("Omni", "connected"), co("ARCA", "not_connected")}, Account: "connected"}, nil)
	if it.Summary != "Conectado em Omni e sessões pessoais; falta ARCA." {
		t.Fatalf("summary %q", it.Summary)
	}
}
