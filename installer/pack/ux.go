package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
)

// Shared UX table used verbatim by the macOS and Windows apps. Keeping it in
// one file keeps both platforms saying the same thing for the same state.

var (
	uxActions = []string{"install", "retry", "recheck", "login", "consent", "open_app", "open_invites", "open_download", "open_git", "save_report", "reopen_browser", "cancel", "close"}
	// Codes of the assistant contract megamind.setup/1 (docs/setup-assistant.md, frente 7).
	setupCodes = map[string]string{
		"ready": "ready", "partial": "ready", "no_org": "personal", "installed": "installed",
		"sync_pending": "pending", "link_required": "pending", "registered": "pending",
		"consent_required": "action_required", "app_running": "action_required", "foreign_app": "action_required",
		"foreign_mm": "action_required", "foreign_agent": "action_required", "git_required": "action_required",
		"login_required": "action_required", "login_failed": "action_required", "site_mismatch": "action_required",
		"account_mismatch": "action_required", "install_required": "action_required",
		"integrity": "error", "download_failed": "error", "install_failed": "error", "verify_failed": "error",
		"mm_status_failed": "error", "companies_failed": "error", "company_sync_error": "error", "mm_outdated": "error",
		"unsupported_platform": "unsupported", "elevated": "unsupported",
	}
	setupOutcomes = []string{"ready", "personal", "installed", "pending", "action_required", "error", "unsupported"}
	appScreens    = []string{"package_invalid", "unsupported", "elevated", "busy", "welcome", "checking", "running", "login_running", "login_cancelled", "no_result", "cancelled"}
	consentTokens = []string{"migrate-legacy", "update-desktop", "install-git"}
	placeholders  = []string{"{consent_text}", "{legacy_identity}", "{legacy_version}", "{desktop_version}", "{desktop_expected}"}
)

type uxScreen struct {
	Title       string   `json:"title"`
	Body        string   `json:"body"`
	Actions     []string `json:"actions"`
	Outcome     string   `json:"outcome,omitempty"`
	AutoRecheck bool     `json:"auto_recheck,omitempty"`
}

type uxTable struct {
	Schema  string              `json:"schema"`
	Screens map[string]uxScreen `json:"screens"`
	Consent map[string]string   `json:"consent"`
	Labels  map[string]string   `json:"labels"`
	Modes   map[string]string   `json:"modes"`
}

func uxCmd(args []string) error {
	fs := flag.NewFlagSet("ux", flag.ContinueOnError)
	file := fs.String("file", "", "ux.json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	b, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	return checkUX(b)
}

func checkUX(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	var t uxTable
	if err := d.Decode(&t); err != nil {
		return err
	}
	if t.Schema != "megamind.installer.ux/1" {
		return errors.New("ux schema")
	}
	need := map[string]string{}
	for c, o := range setupCodes {
		need[c] = o
	}
	for _, o := range setupOutcomes {
		need["outcome:"+o] = ""
	}
	for _, a := range appScreens {
		need["app:"+a] = ""
	}
	for key, want := range need {
		s, ok := t.Screens[key]
		if !ok {
			return fmt.Errorf("missing screen %s", key)
		}
		if s.Outcome != want {
			return fmt.Errorf("screen %s outcome %q, want %q", key, s.Outcome, want)
		}
	}
	for key, s := range t.Screens {
		if _, ok := need[key]; !ok {
			return fmt.Errorf("unknown screen %s", key)
		}
		if strings.TrimSpace(s.Title) == "" || strings.TrimSpace(s.Body) == "" {
			return fmt.Errorf("screen %s needs title and body", key)
		}
		if err := checkText(key, s.Title+" "+s.Body); err != nil {
			return err
		}
		for _, a := range s.Actions {
			if !contains(uxActions, a) {
				return fmt.Errorf("screen %s: unknown action %s", key, a)
			}
		}
		// Every final screen must let the person leave; only transient
		// progress screens (no actions or cancel) may omit it.
		if len(s.Actions) > 0 && !contains(s.Actions, "close") && !contains(s.Actions, "cancel") {
			return fmt.Errorf("screen %s has no way out", key)
		}
		success := s.Outcome == "ready" || s.Outcome == "personal" || s.Outcome == "installed" || key == "outcome:ready" || key == "outcome:personal" || key == "outcome:installed"
		// Wording stays factual: "ready" means enrolled with a live stream at
		// check time (megamind.setup/1); never promise "connected"/"online".
		if success && (strings.Contains(strings.ToLower(s.Title+s.Body), "conectad") || strings.Contains(strings.ToLower(s.Title+s.Body), "online")) {
			return fmt.Errorf("screen %s claims a live connection", key)
		}
		if contains(s.Actions, "open_app") && !success {
			return fmt.Errorf("screen %s offers open_app without success", key)
		}
	}
	for _, tok := range consentTokens {
		if strings.TrimSpace(t.Consent[tok]) == "" {
			return fmt.Errorf("missing consent text %s", tok)
		}
	}
	if len(t.Consent) != len(consentTokens) {
		return errors.New("unexpected consent token")
	}
	for _, a := range uxActions {
		if strings.TrimSpace(t.Labels[a]) == "" {
			return fmt.Errorf("missing label %s", a)
		}
	}
	if len(t.Labels) != len(uxActions) {
		return errors.New("unexpected label")
	}
	for _, m := range modes {
		if strings.TrimSpace(t.Modes[m]) == "" {
			return fmt.Errorf("missing mode %s", m)
		}
	}
	if len(t.Modes) != len(modes) {
		return errors.New("unexpected mode")
	}
	return nil
}

// checkText keeps the person-facing copy free of terminal instructions and of
// unknown placeholders: this installer exists so nobody needs a command line.
func checkText(key, s string) error {
	for _, bad := range []string{"mm ", "mm\n", "Terminal", "PowerShell", "sudo", "--", "`"} {
		if strings.Contains(s, bad) {
			return fmt.Errorf("screen %s mentions %q", key, bad)
		}
	}
	rest := s
	for _, p := range placeholders {
		rest = strings.ReplaceAll(rest, p, "")
	}
	if strings.ContainsAny(rest, "{}") {
		return fmt.Errorf("screen %s has unknown placeholder", key)
	}
	return nil
}
