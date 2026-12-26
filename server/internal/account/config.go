package account

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/henrygd/beszel/internal/remote"
)

// Config is what an operator sets. LoadConfig reads it from the environment.
type Config struct {
	// URL is the public address, a bare https origin.
	URL string
	// Data is the directory with everything the server keeps.
	Data        string
	Mail        mailer
	MailHookKey []byte
	GitHub      *githubApp
	Events      *eventHook
	// MMReleases is the folder with the mm releases this server offers.
	MMReleases string
	// Backups is the folder of the daily backups; empty is none.
	Backups string
	// NoPasswords turns off signing in with a password.
	NoPasswords bool
	// MCPURL is the address of the personal agents (agents.go), and
	// PersonalMCPURL the one of the Mac and WhatsApp.
	MCPURL, PersonalMCPURL string
	// AgentRedirects, when there are any, are the only addresses an agent may
	// receive its access at.
	AgentRedirects []string
	Machines       *remote.Targets
	now            func() time.Time
}

func LoadConfig() (Config, error) {
	c := Config{URL: os.Getenv("MEGAMIND_URL"), Data: env("MEGAMIND_DATA", "data"), NoPasswords: os.Getenv("DISABLE_PASSWORD_AUTH") == "true"}
	c.MMReleases = env("MEGAMIND_MM_RELEASES", filepath.Join(c.Data, "mm"))
	if c.Backups = env("MEGAMIND_BACKUPS", filepath.Join(c.Data, "backups")); c.Backups == "off" {
		c.Backups = ""
	}
	if err := checkAddress(c.URL); err != nil {
		return c, fmt.Errorf("MEGAMIND_URL: %w", err)
	}
	if os.Getenv("MEGAMIND_SKILLS_DIR") != "" {
		return c, fmt.Errorf("MEGAMIND_SKILLS_DIR would give every company the same skills: use <COMPANY>_SKILLS_DIR, or the folder skills in the data of each company")
	}
	var err error
	if c.Mail, err = LoadMailer(c.URL); err != nil {
		return c, err
	}
	if c.MailHookKey, err = LoadMailHook(os.Getenv("RESEND_WEBHOOK_SECRET_FILE")); err != nil {
		return c, err
	}
	if c.GitHub, err = LoadGitHub(); err != nil {
		return c, err
	}
	if c.Events, err = LoadEventHook(); err != nil {
		return c, err
	}
	c.MCPURL, c.PersonalMCPURL = env("MEGAMIND_MCP_URL", c.URL+"/mcp"), env("MEGAMIND_PERSONAL_MCP_URL", c.URL+"/pessoal/mcp")
	for name, v := range map[string]string{"MEGAMIND_MCP_URL": c.MCPURL, "MEGAMIND_PERSONAL_MCP_URL": c.PersonalMCPURL} {
		if !mcpAddress.MatchString(v) || strings.Contains(v, "/api/") {
			return c, fmt.Errorf("%s: expected an https address ending in /mcp", name)
		}
	}
	if mcpPath(c.MCPURL) == mcpPath(c.PersonalMCPURL) {
		return c, fmt.Errorf("MEGAMIND_MCP_URL and MEGAMIND_PERSONAL_MCP_URL need different paths")
	}
	if c.AgentRedirects, err = parseRedirects(os.Getenv("MEGAMIND_OAUTH_REDIRECT_ALLOWLIST")); err != nil {
		return c, err
	}
	c.Machines, err = remote.Load()
	return c, err
}

var mcpAddress = regexp.MustCompile(`^https://(\[[0-9a-fA-F:]+\]|[a-zA-Z0-9.-]+)(:[0-9]{1,5})?(/[a-zA-Z0-9_-]+)*/mcp$`)

func mcpPath(address string) string { u, _ := url.Parse(address); return u.Path }

// The address is written into scripts and pages, so only plain hosts pass.
var plainAddress = regexp.MustCompile(`^https://(\[[0-9a-fA-F:]+\]|[a-zA-Z0-9.-]+)(:[0-9]{1,5})?$`)

func checkAddress(v string) error {
	if u, err := url.Parse(v); err != nil || u.Hostname() == "" || !plainAddress.MatchString(v) {
		return fmt.Errorf("expected the server's https address without a path, like https://megamind.example.com")
	}
	return nil
}
