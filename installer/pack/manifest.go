package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Schema of manifest.json. The embedded copy (inside the package) omits
// Package and Signing; the release copy next to the package carries both.
const manifestSchema = "megamind.installer.v1"

var (
	modes         = []string{"completo", "terminal", "agente"}
	platforms     = map[string]string{"macos-arm64": "sh", "windows-x64": "ps1"}
	packageExt    = map[string]string{"macos-arm64": "dmg", "windows-x64": "exe"}
	hexSHA        = regexp.MustCompile(`^[0-9a-f]{64}$`)
	semver        = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})$`)
	siteOrigin    = regexp.MustCompile(`^https://[a-zA-Z0-9.-]+(:[0-9]{1,5})?$`) // same rule as control/setup.go
	placeholder   = regexp.MustCompile(`@[A-Z][A-Z_]*@`)
	teamID        = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	thumbprint    = regexp.MustCompile(`^[A-F0-9]{40}$`)
	maxAssistant  = 1 << 20
	reservedHosts = []string{"localhost", ".localhost", ".test", ".invalid", ".example", ".local", ".internal"}
)

type Assistant struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
}

type Package struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type Signing struct {
	Kind       string `json:"kind"`
	TeamID     string `json:"team_id,omitempty"`
	Thumbprint string `json:"thumbprint,omitempty"`
}

type Manifest struct {
	Schema     string               `json:"schema"`
	Channel    string               `json:"channel"`
	Platform   string               `json:"platform"`
	Version    string               `json:"version"`
	Site       string               `json:"site"`
	Assistants map[string]Assistant `json:"assistants"`
	Package    *Package             `json:"package,omitempty"`
	Signing    *Signing             `json:"signing,omitempty"`
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func packageName(version, channel, platform string) string {
	dev := ""
	if channel == "dev" {
		dev = "-dev"
	}
	return "Megamind-Instalador-" + version + dev + "-" + platform + "." + packageExt[platform]
}

// checkSite accepts only an https origin; production also refuses names that
// can never be the public site, so a staging or local build cannot be signed
// as production by mistake.
func checkSite(site, channel string) error {
	if !siteOrigin.MatchString(site) {
		return fmt.Errorf("site must be an https origin without path: %q", site)
	}
	if channel == "prod" {
		u, _ := url.Parse(site)
		host := strings.ToLower(u.Hostname())
		for _, r := range reservedHosts {
			if host == strings.TrimPrefix(r, ".") || (strings.HasPrefix(r, ".") && strings.HasSuffix(host, r)) {
				return fmt.Errorf("prod site cannot use reserved host %q", host)
			}
		}
		if regexp.MustCompile(`^[0-9.]+$`).MatchString(host) || u.Port() != "" {
			return fmt.Errorf("prod site must be a DNS name on the default port")
		}
	}
	return nil
}

// checkAssistant rejects anything that is not a fully rendered assistant for
// this site: wrong size, leftover template placeholders, invalid UTF-8 or a
// script rendered for another origin.
func checkAssistant(platform, site string, body []byte) error {
	if len(body) == 0 || len(body) > maxAssistant {
		return errors.New("empty or oversized assistant")
	}
	if !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 {
		return errors.New("assistant is not UTF-8 text")
	}
	if m := placeholder.Find(body); m != nil {
		return fmt.Errorf("assistant has unrendered placeholder %s", m)
	}
	if !bytes.Contains(body, []byte("'"+site+"'")) {
		return fmt.Errorf("assistant was not rendered for %s", site)
	}
	if platform == "macos-arm64" && !bytes.HasPrefix(body, []byte("#!")) {
		return errors.New("shell assistant without interpreter line")
	}
	return nil
}

func (m *Manifest) validate(release bool) error {
	if m.Schema != manifestSchema {
		return fmt.Errorf("schema %q", m.Schema)
	}
	if m.Channel != "dev" && m.Channel != "prod" {
		return fmt.Errorf("channel %q", m.Channel)
	}
	ext, ok := platforms[m.Platform]
	if !ok {
		return fmt.Errorf("platform %q", m.Platform)
	}
	if !semver.MatchString(m.Version) {
		return fmt.Errorf("version %q", m.Version)
	}
	if err := checkSite(m.Site, m.Channel); err != nil {
		return err
	}
	if len(m.Assistants) != len(modes) {
		return errors.New("manifest must list exactly completo, terminal and agente")
	}
	for _, mode := range modes {
		a, ok := m.Assistants[mode]
		if !ok || a.File != mode+"."+ext || !hexSHA.MatchString(a.SHA256) {
			return fmt.Errorf("assistant %s invalid", mode)
		}
	}
	if !release {
		if m.Package != nil || m.Signing != nil {
			return errors.New("embedded manifest must not carry package or signing")
		}
		return nil
	}
	if m.Package == nil || m.Signing == nil {
		return errors.New("release manifest needs package and signing")
	}
	if m.Package.File != packageName(m.Version, m.Channel, m.Platform) || !hexSHA.MatchString(m.Package.SHA256) || m.Package.Size <= 0 {
		return errors.New("package entry invalid")
	}
	return checkSigning(m.Channel, m.Platform, *m.Signing)
}

// checkSigning is where dev and prod never mix: prod requires the real
// platform signature with a pinned identity, dev can never claim one.
func checkSigning(channel, platform string, s Signing) error {
	switch {
	case channel == "prod" && platform == "macos-arm64":
		if s.Kind != "developer-id" || !teamID.MatchString(s.TeamID) || s.Thumbprint != "" {
			return errors.New("prod mac needs developer-id with team_id")
		}
	case channel == "prod" && platform == "windows-x64":
		if s.Kind != "authenticode" || !thumbprint.MatchString(s.Thumbprint) || s.TeamID != "" {
			return errors.New("prod windows needs authenticode with thumbprint")
		}
	case channel == "dev" && platform == "macos-arm64":
		if s.Kind != "adhoc" || s.TeamID != "" || s.Thumbprint != "" {
			return errors.New("dev mac is ad hoc signed only")
		}
	case channel == "dev" && platform == "windows-x64":
		if s.Kind != "none" || s.TeamID != "" || s.Thumbprint != "" {
			return errors.New("dev windows is unsigned")
		}
	default:
		return errors.New("bad channel/platform")
	}
	return nil
}

func decodeManifest(b []byte, release bool) (*Manifest, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	var m Manifest
	if err := d.Decode(&m); err != nil {
		return nil, err
	}
	if d.More() {
		return nil, errors.New("trailing data")
	}
	return &m, m.validate(release)
}

func encodeManifest(m *Manifest) []byte {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		panic(err)
	}
	return append(b, '\n')
}

// parsePins reads "<sha256>  <file>" lines (sha256sum format), requiring
// exactly the three assistants of the platform.
func parsePins(b []byte, platform string) (map[string]string, error) {
	ext := platforms[platform]
	pins := map[string]string{}
	for _, line := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 || !hexSHA.MatchString(f[0]) {
			return nil, fmt.Errorf("bad pin line %q", line)
		}
		name := strings.TrimPrefix(f[1], "*")
		mode, ok := strings.CutSuffix(name, "."+ext)
		if !ok || !contains(modes, mode) {
			return nil, fmt.Errorf("unexpected pin file %q", name)
		}
		if _, dup := pins[mode]; dup {
			return nil, fmt.Errorf("duplicate pin %q", name)
		}
		pins[mode] = f[0]
	}
	if len(pins) != len(modes) {
		return nil, errors.New("pins must cover completo, terminal and agente")
	}
	return pins, nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
