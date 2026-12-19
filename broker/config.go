package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const defaultRedirects = "https://claude.ai/api/mcp/auth_callback,https://claude.com/api/mcp/auth_callback"

type company struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Issuer string `json:"issuer"`
	Prefix string `json:"prefix"`
	MCP    string `json:"mcp_url"`
}

type config struct {
	publicURL, publicOrigin, publicPath, db, listen string
	key                                             []byte
	personal                                        connector
	personalHub                                     int
	redirects                                       map[string]bool
	loopbackRedirects                               bool
	companies                                       []company
	remote                                          remoteConfig
	trustedProxy                                    *net.IPNet
	serviceTokens, ownersSync                       map[string]string
	// siteIssuer is the Megamind site (control) of the account link; empty
	// turns the personal-area tools off.
	siteIssuer string
}

var companyID = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
var prefixPath = regexp.MustCompile(`^(/[a-zA-Z0-9_-]+)+$`)

func envDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func webURL(raw string, loopback bool) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || strings.ContainsAny(raw, "#\\\"") || u.Hostname() == "" || u.User != nil || !strings.HasPrefix(raw, u.Scheme+"://") {
		return nil, false
	}
	ip := net.ParseIP(u.Hostname())
	return u, u.Scheme == "https" || (loopback && u.Scheme == "http" && (u.Hostname() == "localhost" || ip.IsLoopback()))
}

func validRedirect(raw string) bool {
	u, ok := webURL(raw, true)
	if !ok {
		return false
	}
	q, err := url.ParseQuery(u.RawQuery)
	return err == nil && !q.Has("code") && !q.Has("state") && !q.Has("error")
}

func origin(raw string, loopback bool) bool {
	u, ok := webURL(raw, loopback)
	return ok && raw == u.Scheme+"://"+u.Host
}

func loadConfig() (config, error) {
	c := config{publicURL: strings.TrimRight(os.Getenv("BROKER_PUBLIC_URL"), "/"), db: envDefault("BROKER_DB", "broker.sqlite"), listen: envDefault("BROKER_LISTEN", "127.0.0.1:8790"), redirects: map[string]bool{}}
	u, ok := webURL(c.publicURL, false)
	if !ok || u.ForceQuery || u.RawQuery != "" || u.RawPath != "" || (u.Path != "" && !prefixPath.MatchString(u.Path)) {
		return c, errors.New("BROKER_PUBLIC_URL deve ser uma URL HTTPS sem query ou fragmento, com caminho opcional")
	}
	c.publicOrigin, c.publicPath = u.Scheme+"://"+u.Host, u.Path
	var err error
	c.key, err = base64.StdEncoding.DecodeString(os.Getenv("BROKER_ENCRYPTION_KEY"))
	if err != nil || len(c.key) != 32 {
		return c, errors.New("BROKER_ENCRYPTION_KEY deve conter 32 bytes em base64")
	}
	for _, value := range strings.Split(envDefault("BROKER_REDIRECT_ALLOWLIST", defaultRedirects), ",") {
		raw := strings.TrimSpace(value)
		if !validRedirect(raw) {
			return c, errors.New("BROKER_REDIRECT_ALLOWLIST contém uma URL inválida")
		}
		c.redirects[raw] = true
	}
	c.loopbackRedirects = os.Getenv("BROKER_LOOPBACK_REDIRECTS") == "1"
	if raw := os.Getenv("BROKER_TRUSTED_PROXY_CIDR"); raw != "" {
		_, c.trustedProxy, err = net.ParseCIDR(raw)
		if err != nil {
			return c, errors.New("BROKER_TRUSTED_PROXY_CIDR inválido")
		}
	}
	c.companies = []company{
		{"arca", "ARCA", "https://mainframe.arcatech.com.br", "/api/arca", "https://mainframe.arcatech.com.br/api/arca/mcp"},
		{"omni", "Omni", "https://mainframe.ogtecnologia.com.br", "/api/omni", "https://mainframe.ogtecnologia.com.br/api/omni/mcp"},
	}
	file, raw := os.Getenv("BROKER_COMPANIES_FILE"), os.Getenv("BROKER_COMPANIES_JSON")
	if file != "" && raw != "" {
		return c, errors.New("use apenas um de BROKER_COMPANIES_FILE e BROKER_COMPANIES_JSON")
	}
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return c, err
		}
		if len(data) == 0 {
			return c, errors.New("arquivo de empresas vazio")
		}
		raw = string(data)
	}
	if raw != "" {
		c.companies = nil
		if err := decodeJSONFromString(raw, &c.companies); err != nil {
			return c, fmt.Errorf("configuração de empresas: %w", err)
		}
	}
	if len(c.companies) == 0 || len(c.companies) > 32 {
		return c, errors.New("configure de 1 a 32 empresas")
	}
	seen := map[string]bool{}
	for _, hub := range c.companies {
		if !companyID.MatchString(hub.ID) || typedKinds[hub.ID] || seen[hub.ID] || strings.TrimSpace(hub.Label) == "" || !origin(hub.Issuer, true) || !prefixPath.MatchString(hub.Prefix) || hub.MCP != hub.Issuer+hub.Prefix+"/mcp" {
			return c, fmt.Errorf("empresa inválida: %q", hub.ID)
		}
		seen[hub.ID] = true
	}
	if raw := strings.TrimRight(os.Getenv("BROKER_SITE_ISSUER"), "/"); raw != "" {
		if !origin(raw, true) {
			return c, errors.New("BROKER_SITE_ISSUER deve ser a origem HTTPS do site Megamind, sem caminho")
		}
		c.siteIssuer = raw
	}
	if raw := strings.TrimRight(os.Getenv("BROKER_PERSONAL_PUBLIC_URL"), "/"); raw != "" {
		p, ok := webURL(raw, false)
		if !ok || p.ForceQuery || p.RawQuery != "" || p.RawPath != "" || !prefixPath.MatchString(p.Path) || p.Path == c.publicPath || strings.HasPrefix(p.Path, c.publicPath+"/") && c.publicPath != "" || strings.HasPrefix(c.publicPath, p.Path+"/") {
			return c, errors.New("BROKER_PERSONAL_PUBLIC_URL deve ser uma URL HTTPS com caminho próprio, sem query ou fragmento")
		}
		c.personal = connector{url: raw, origin: p.Scheme + "://" + p.Host, path: p.Path, personal: true}
		hubID := envDefault("BROKER_PERSONAL_HUB", "omni")
		c.personalHub = slices.IndexFunc(c.companies, func(h company) bool { return h.ID == hubID })
		if c.personalHub < 0 {
			return c, errors.New("BROKER_PERSONAL_HUB não está configurado na lista de empresas")
		}
	}
	for _, setting := range []struct {
		name string
		dest *map[string]string
	}{
		{"BROKER_HUB_SERVICE_TOKENS_JSON", &c.serviceTokens}, {"BROKER_OWNERS_SYNC_HOOKS_JSON", &c.ownersSync},
	} {
		if raw := os.Getenv(setting.name); raw != "" {
			if err := decodeJSONFromString(raw, setting.dest); err != nil {
				return c, fmt.Errorf("invalid %s", setting.name)
			}
		}
	}
	tokens := map[string]bool{}
	for id, token := range c.serviceTokens {
		if !seen[id] || len(token) < 32 || strings.ContainsAny(token, " \t\r\n") || tokens[token] {
			return c, errors.New("invalid tenant-scoped broker service credential")
		}
		tokens[token] = true
	}
	for id, path := range c.ownersSync {
		if c.serviceTokens[id] == "" || !filepath.IsAbs(path) {
			return c, errors.New("invalid owners-sync hook")
		}
	}
	c.remote, err = loadRemote(seen)
	return c, err
}

func decodeJSONFromString(raw string, out any) error {
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("JSON extra")
	}
	return nil
}

// redirectAllowed accepts the configured redirects and, with
// BROKER_LOOPBACK_REDIRECTS=1, a native client's loopback callback
// (http://localhost:<port>/callback, RFC 8252 §7.3), the form Claude Code
// uses. PKCE is mandatory for every client, so a code sent to a loopback
// address is useless to anyone but the app that started the flow.
func (c config) redirectAllowed(raw string) bool {
	if c.redirects[raw] {
		return true
	}
	if !c.loopbackRedirects {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "/callback" {
		return false
	}
	if host := u.Hostname(); host != "localhost" && host != "127.0.0.1" {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port >= 1024 && port <= 65535 && u.Host == u.Hostname()+":"+u.Port()
}

// typedKinds are address kinds a company id may not take, so that
// "session:<id>" and the like never read as a company.
var typedKinds = map[string]bool{"session": true, "direct": true, "request": true, "chat": true, "actor": true, "device": true, "dm": true}
