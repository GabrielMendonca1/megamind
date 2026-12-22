package account

import (
	"fmt"
	"net/url"
	"os"
	"time"
)

// Config is what an operator sets. LoadConfig reads it from the environment.
type Config struct {
	// URL is the public address, a bare https origin.
	URL string
	// Data is the directory with everything the server keeps.
	Data            string
	Mail            mailer
	MailHookKey     []byte
	GitHub          *githubApp
	BrokerRedirects map[string]bool
	now             func() time.Time
}

func LoadConfig() (Config, error) {
	c := Config{URL: os.Getenv("MEGAMIND_URL"), Data: env("MEGAMIND_DATA", "data")}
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
	c.BrokerRedirects, err = ParseRedirects(os.Getenv("MEGAMIND_BROKER_REDIRECTS"))
	return c, err
}

func checkAddress(v string) error {
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || v != "https://"+u.Host {
		return fmt.Errorf("expected the server's https address without a path, like https://megamind.example.com")
	}
	return nil
}
