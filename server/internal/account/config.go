package account

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"time"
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
	// NoPasswords turns off signing in with a password.
	NoPasswords     bool
	BrokerRedirects map[string]bool
	now             func() time.Time
}

func LoadConfig() (Config, error) {
	c := Config{URL: os.Getenv("MEGAMIND_URL"), Data: env("MEGAMIND_DATA", "data"), NoPasswords: os.Getenv("DISABLE_PASSWORD_AUTH") == "true"}
	c.MMReleases = env("MEGAMIND_MM_RELEASES", filepath.Join(c.Data, "mm"))
	if err := checkAddress(c.URL); err != nil {
		return c, fmt.Errorf("MEGAMIND_URL: %w", err)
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
	c.BrokerRedirects, err = ParseRedirects(os.Getenv("MEGAMIND_BROKER_REDIRECTS"))
	return c, err
}

// The address is written into scripts and pages, so only plain hosts pass.
var plainAddress = regexp.MustCompile(`^https://(\[[0-9a-fA-F:]+\]|[a-zA-Z0-9.-]+)(:[0-9]{1,5})?$`)

func checkAddress(v string) error {
	if u, err := url.Parse(v); err != nil || u.Hostname() == "" || !plainAddress.MatchString(v) {
		return fmt.Errorf("expected the server's https address without a path, like https://megamind.example.com")
	}
	return nil
}
