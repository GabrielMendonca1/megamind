package remote

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"megamind/node/internal/agentfiles"
)

// Identity is GET /api/me.
type Identity struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

// Company is one row of GET /api/me/companies (contract §3).
type Company struct {
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	MCPURL    string `json:"mcp_url"`
	EventsURL string `json:"events_url"`
	APIPrefix string `json:"api_prefix"`
	Role      string `json:"role"`
	State     string `json:"state"`
}

func (c Company) DisplayName() string {
	if c.Slug == "lumen" {
		return "Personal"
	}
	return c.Name
}

var apiPrefix = regexp.MustCompile(`^/(?:[\w.-]+/)*[\w.-]+$`)

// ProjectID is the §1 project id format.
var ProjectID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Validate applies the App's companySchema: HTTPS endpoints on one origin
// and a clean registered api_prefix.
func (c Company) Validate() error {
	if !agentfiles.ValidSlug(c.Slug) || strings.TrimSpace(c.Name) == "" || c.State != "active" {
		return errors.New("invalid company")
	}
	mcp, err := SafeHTTPS(c.MCPURL)
	if err != nil {
		return err
	}
	events, err := SafeHTTPS(c.EventsURL)
	if err != nil {
		return err
	}
	if mcp.Scheme+"://"+mcp.Host != events.Scheme+"://"+events.Host {
		return errors.New("company endpoints differ in origin")
	}
	if !apiPrefix.MatchString(c.APIPrefix) {
		return errors.New("invalid api_prefix")
	}
	for part := range strings.SplitSeq(c.APIPrefix, "/") {
		if part == "." || part == ".." {
			return errors.New("invalid api_prefix")
		}
	}
	return nil
}

// Origin is the hub origin (scheme://host[:port]).
func (c Company) Origin() string {
	u, err := SafeHTTPS(c.MCPURL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// API is <origin><api_prefix>; clients never hardcode /api/<slug>.
func (c Company) API() string { return c.Origin() + c.APIPrefix }

// Site is the site API with an account access token.
type Site struct {
	Issuer string
	HTTP   *http.Client
}

// Me returns the signed-in identity.
func (s *Site) Me(ctx context.Context, access string) (Identity, error) {
	var id Identity
	err := do(ctx, s.HTTP, request{url: s.Issuer + "/api/me", bearer: access, out: &id})
	if err == nil && !agentfiles.AccountID.MatchString(id.ID) {
		err = errors.New("invalid Megamind identity")
	}
	return id, err
}

// Companies lists the active memberships. Rows that fail validation are an
// error: a partial list must never look like a removal. A company must be at
// this server's own address: what mm sends to a company would otherwise go
// wherever a server says.
func (s *Site) Companies(ctx context.Context, access string) ([]Company, error) {
	var rows []Company
	if err := do(ctx, s.HTTP, request{url: s.Issuer + "/api/me/companies", bearer: access, out: &rows}); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, c := range rows {
		if err := c.Validate(); err != nil {
			return nil, err
		}
		if origin := c.Origin(); origin != s.Issuer {
			return nil, fmt.Errorf("%s lists company %q at another address, %s", s.Issuer, c.Slug, origin)
		}
		if seen[c.Slug] {
			return nil, errors.New("duplicate company")
		}
		seen[c.Slug] = true
	}
	if rows == nil {
		rows = []Company{}
	}
	return rows, nil
}

// Device is this computer as a company knows it.
type Device struct {
	DeviceID string `json:"device_id"`
	User     string `json:"user"`
	Role     string `json:"role"`
}

// AddDevice registers this computer in a company. The bearer stays here; the
// server gets its hash. Repeating the call returns the same device.
func (s *Site) AddDevice(ctx context.Context, access, slug, credentialHash, label string) (Device, error) {
	var d Device
	err := do(ctx, s.HTTP, request{method: http.MethodPost, url: s.Issuer + "/api/me/companies/" + slug + "/devices", bearer: access,
		json: map[string]string{"credential_hash": credentialHash, "label": label}, out: &d})
	if err == nil && (d.DeviceID == "" || d.User == "") {
		err = errors.New("invalid device response")
	}
	return d, err
}
