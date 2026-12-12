// Package agentfiles writes the files the Agent reads (contract §6):
//
//	<root>/active.json                                 {account} | {signed_out} | {personal}
//	<root>/accounts/<account>/companies/<slug>.json    company profile
//	<root>/accounts/<account>/companies/<slug>.token   device bearer + "\n"
//
// The bytes match the App's company-files.ts (JSON.stringify, no whitespace,
// keys in this order), so the Agent sees no difference between writers.
package agentfiles

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"megamind/node/internal/fsx"
)

var (
	// AccountID is the site account format (contract §1).
	AccountID = regexp.MustCompile(`^acc_[a-z2-7]{20}$`)
	slugRe    = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	reserved  = map[string]bool{"www": true, "api": true, "app": true, "id": true, "personal": true, "none": true, "custom": true}
)

// ValidSlug applies contract §1 and the reserved list.
func ValidSlug(slug string) bool { return slugRe.MatchString(slug) && !reserved[slug] }

// Company is the subset of a directory company the Agent needs.
type Company struct {
	Slug      string
	Name      string
	MCPURL    string
	EventsURL string
}

// Files writes under one root.
type Files struct {
	Root string
	// Protect restricts a directory; tests may replace it.
	Protect func(string) error
}

// New returns Files for root with the platform directory protection.
func New(root string) *Files { return &Files{Root: root, Protect: fsx.ProtectDir} }

// CompanyDir is <root>/accounts/<account>/companies.
func (f *Files) CompanyDir(account string) string {
	return filepath.Join(f.Root, "accounts", account, "companies")
}

// ConfigPath is the company JSON path the Agent selects by.
func (f *Files) ConfigPath(account, slug string) string {
	return filepath.Join(f.CompanyDir(account), slug+".json")
}

// TokenPath is the bearer file referenced by token_file.
func (f *Files) TokenPath(account, slug string) string {
	return filepath.Join(f.CompanyDir(account), slug+".token")
}

// Write stores the bearer, then the profile that points at it.
func (f *Files) Write(account string, c Company, bearer string) error {
	if !AccountID.MatchString(account) || !ValidSlug(c.Slug) || strings.TrimSpace(c.Name) == "" || bearer == "" || strings.ContainsAny(bearer, "\r\n") {
		return errors.New("invalid company file input")
	}
	dir := f.CompanyDir(account)
	for _, p := range []string{f.Root, filepath.Join(f.Root, "accounts"), filepath.Join(f.Root, "accounts", account), dir} {
		if err := f.Protect(p); err != nil {
			return err
		}
	}
	token := f.TokenPath(account, c.Slug)
	if err := fsx.WriteFile(token, []byte(bearer+"\n")); err != nil {
		return err
	}
	body, err := CompanyJSON(account, c, token)
	if err != nil {
		return err
	}
	return fsx.WriteFile(f.ConfigPath(account, c.Slug), body)
}

// Active is the active.json marker.
type Active struct {
	Account   string
	SignedOut bool
	Personal  bool
}

// Activate writes active.json.
func (f *Files) Activate(a Active) error {
	if err := f.Protect(f.Root); err != nil {
		return err
	}
	var body string
	switch {
	case a.Account != "":
		if !AccountID.MatchString(a.Account) {
			return errors.New("invalid account")
		}
		body = `{"account":` + Quote(a.Account) + `}`
	case a.Personal:
		body = `{"personal":true}`
	default:
		body = `{"signed_out":true}`
	}
	return fsx.WriteFile(filepath.Join(f.Root, "active.json"), []byte(body))
}

// Remove deletes one company's files, or the whole company folder of the
// account when slug is empty.
func (f *Files) Remove(account, slug string) error {
	if !AccountID.MatchString(account) {
		return errors.New("invalid account")
	}
	if slug == "" {
		return os.RemoveAll(f.CompanyDir(account))
	}
	if !ValidSlug(slug) {
		return errors.New("invalid slug")
	}
	if err := fsx.Remove(f.ConfigPath(account, slug)); err != nil {
		return err
	}
	return fsx.Remove(f.TokenPath(account, slug))
}

// CompanyJSON renders the profile exactly as JSON.stringify would.
func CompanyJSON(account string, c Company, tokenFile string) ([]byte, error) {
	fields := [][2]string{{"slug", c.Slug}, {"name", c.Name}, {"account", account}, {"mcp_url", c.MCPURL}, {"events_url", c.EventsURL}, {"token_file", tokenFile}}
	var b strings.Builder
	b.WriteByte('{')
	for i, kv := range fields {
		if !utf8.ValidString(kv[1]) {
			return nil, fmt.Errorf("%s is not valid UTF-8", kv[0])
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(Quote(kv[0]))
		b.WriteByte(':')
		b.WriteString(Quote(kv[1]))
	}
	b.WriteByte('}')
	return []byte(b.String()), nil
}

// Quote is ECMAScript JSON.stringify for a well-formed string: only '"',
// '\\' and C0 controls are escaped; everything else, U+2028/9 and HTML
// characters included, is written as UTF-8.
func Quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
