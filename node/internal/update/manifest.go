// Package update keeps the installed mm current. It reads the files of the
// project's GitHub releases (docs/mm-releases.md), below the origin in
// node/release:
//
//	/latest/download/latest           the version, as text
//	/download/v<v>/SHA256SUMS         "version <v>", "channel <c>", then "<sha256>  <asset>"
//	/download/v<v>/SHA256SUMS.sig     RSA-3072 PKCS#1 v1.5 signature over SHA-256 of SHA256SUMS
//	/download/v<v>/<asset>            the binaries
//
// SHA256SUMS is the signed manifest: mm trusts it only under the release key
// compiled in (the same key the installers pin), for its own channel, for a
// strictly newer version. "latest" is only a hint; the signed version line
// decides.
package update

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"megamind/node/release"
)

var versionRE = regexp.MustCompile(`^v?([0-9]{1,9})\.([0-9]{1,9})\.([0-9]{1,9})(?:-([A-Za-z0-9][A-Za-z0-9.-]{0,31}))?$`)

// ValidVersion reports a release version (the format release.sh accepts).
func ValidVersion(v string) bool { return versionRE.MatchString(v) }

// Compare orders two valid versions like SemVer: numbers first, a
// pre-release sorts before its release. ok is false if either is invalid.
func Compare(a, b string) (c int, ok bool) {
	ma, mb := versionRE.FindStringSubmatch(a), versionRE.FindStringSubmatch(b)
	if ma == nil || mb == nil {
		return 0, false
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(ma[i])
		y, _ := strconv.Atoi(mb[i])
		if x != y {
			return cmpInt(x, y), true
		}
	}
	pa, pb := ma[4], mb[4]
	switch {
	case pa == pb:
		return 0, true
	case pa == "":
		return 1, true
	case pb == "":
		return -1, true
	}
	fa, fb := strings.Split(pa, "."), strings.Split(pb, ".")
	for i := 0; i < len(fa) && i < len(fb); i++ {
		if fa[i] == fb[i] {
			continue
		}
		x, xerr := strconv.Atoi(fa[i])
		y, yerr := strconv.Atoi(fb[i])
		switch {
		case xerr == nil && yerr == nil:
			return cmpInt(x, y), true
		case xerr == nil:
			return -1, true
		case yerr == nil:
			return 1, true
		}
		return strings.Compare(fa[i], fb[i]), true
	}
	return cmpInt(len(fa), len(fb)), true
}

func cmpInt(x, y int) int {
	switch {
	case x < y:
		return -1
	case x > y:
		return 1
	}
	return 0
}

// Newer reports whether candidate is strictly newer than current. Invalid
// versions are never newer, so a development build is never "updated".
func Newer(candidate, current string) bool {
	c, ok := Compare(candidate, current)
	return ok && c > 0
}

var assets = map[string]string{
	"darwin/arm64":  "mm-darwin-arm64",
	"darwin/amd64":  "mm-darwin-amd64",
	"windows/amd64": "mm-windows-amd64.exe",
	"windows/arm64": "mm-windows-arm64.exe",
}

// Asset is the release file for a platform, or "" where there is none.
func Asset(goos, goarch string) string { return assets[goos+"/"+goarch] }

// Manifest is a verified SHA256SUMS.
type Manifest struct {
	Version string
	Channel string
	Files   map[string]string // asset -> lowercase hex SHA-256
}

var sumLine = regexp.MustCompile(`^([0-9a-f]{64})  ([A-Za-z0-9][A-Za-z0-9._-]{0,63})$`)

// Verify checks the signature of sums under key, then parses it strictly.
func Verify(sums, sig []byte, key *rsa.PublicKey) (Manifest, error) {
	if key == nil || key.N.BitLen() < 3072 {
		return Manifest{}, errors.New("no release key")
	}
	digest := sha256.Sum256(sums)
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig); err != nil {
		return Manifest{}, errors.New("bad release signature")
	}
	return parseSums(sums)
}

func parseSums(sums []byte) (Manifest, error) {
	if len(sums) == 0 || sums[len(sums)-1] != '\n' {
		return Manifest{}, errors.New("malformed SHA256SUMS")
	}
	lines := strings.Split(string(sums[:len(sums)-1]), "\n")
	if len(lines) < 3 {
		return Manifest{}, errors.New("malformed SHA256SUMS")
	}
	m := Manifest{Files: map[string]string{}}
	var ok1, ok2 bool
	m.Version, ok1 = strings.CutPrefix(lines[0], "version ")
	m.Channel, ok2 = strings.CutPrefix(lines[1], "channel ")
	if !ok1 || !ok2 || !ValidVersion(m.Version) || (m.Channel != "production" && m.Channel != "testing") {
		return Manifest{}, errors.New("malformed SHA256SUMS header")
	}
	for _, line := range lines[2:] {
		g := sumLine.FindStringSubmatch(line)
		if g == nil {
			return Manifest{}, errors.New("malformed SHA256SUMS line")
		}
		if _, dup := m.Files[g[2]]; dup {
			return Manifest{}, errors.New("duplicate SHA256SUMS entry")
		}
		m.Files[g[2]] = g[1]
	}
	return m, nil
}

// Release is one verified offer: a newer version for this platform.
type Release struct {
	Version string `json:"version"`
	Asset   string `json:"asset"`
	SHA256  string `json:"sha256"`
}

// Offer applies the update rules to a verified manifest: the version the
// release page named, this build's channel, a strictly newer version and an asset
// for this platform.
func (m Manifest) Offer(named, channel, current, asset string) (Release, error) {
	switch {
	case m.Version != named:
		return Release{}, fmt.Errorf("signed version %s does not match latest %s", m.Version, named)
	case m.Channel != channel:
		return Release{}, fmt.Errorf("release channel %s, this build is %s", m.Channel, channel)
	case !Newer(m.Version, current):
		return Release{}, fmt.Errorf("%s is not newer than %s (never downgrade)", m.Version, current)
	case asset == "" || m.Files[asset] == "":
		return Release{}, fmt.Errorf("release %s has no binary for this platform", m.Version)
	}
	return Release{Version: m.Version, Asset: asset, SHA256: m.Files[asset]}, nil
}

// Source is where releases come from and how they are trusted.
type Source struct {
	Origin  string // the releases address, no trailing slash
	Key     *rsa.PublicKey
	Channel string // production or testing
	HTTP    *http.Client
	GOOS    string
	GOARCH  string
}

// ErrUpToDate means there is nothing newer for this build.
var ErrUpToDate = errors.New("up to date")

// ParseKey reads a PEM RSA public key (PKIX).
func ParseKey(raw []byte) (*rsa.PublicKey, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("no PEM public key")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := pub.(*rsa.PublicKey)
	if !ok || key.N.BitLen() < 3072 {
		return nil, errors.New("not an RSA-3072 public key")
	}
	return key, nil
}

// ReleaseKey is the compiled-in production key.
func ReleaseKey() *rsa.PublicKey {
	key, err := ParseKey(release.Key)
	if err != nil {
		panic("mm release key: " + err.Error())
	}
	return key
}

func (s Source) file(version, name string) string {
	return s.Origin + "/download/v" + version + "/" + name
}

func (s Source) get(ctx context.Context, address string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := s.open(ctx, address)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%s: too large", address)
	}
	return raw, nil
}

// maxRedirects: GitHub answers "latest" with one to the version, and a file
// with one to its file host.
const maxRedirects = 3

func httpsOnly(u *url.URL) error {
	if u.Scheme != "https" || u.Host == "" || u.User != nil {
		return fmt.Errorf("refusing %s://%s: releases come over https only", u.Scheme, u.Host)
	}
	return nil
}

// open GETs address and requires a 200. Every hop is https and they are few.
// Where the bytes come from does not matter beyond that: they are checked.
func (s Source) open(ctx context.Context, address string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	if err := httpsOnly(req.URL); err != nil {
		return nil, err
	}
	req.Header.Set("Cache-Control", "no-cache")
	client := *s.HTTP
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects {
			return fmt.Errorf("more than %d redirects", maxRedirects)
		}
		return httpsOnly(next.URL)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", address, resp.Status)
	}
	return resp, nil
}

// Check returns the newer release for this platform, or ErrUpToDate.
func (s Source) Check(ctx context.Context, current string) (Release, error) {
	raw, err := s.get(ctx, s.Origin+"/latest/download/latest", 128)
	if err != nil {
		return Release{}, err
	}
	named := strings.TrimSpace(string(raw))
	if !ValidVersion(named) {
		return Release{}, errors.New("the latest release names no valid version")
	}
	if !Newer(named, current) {
		return Release{}, ErrUpToDate
	}
	sums, err := s.get(ctx, s.file(named, "SHA256SUMS"), 64<<10)
	if err != nil {
		return Release{}, err
	}
	sig, err := s.get(ctx, s.file(named, "SHA256SUMS.sig"), 4<<10)
	if err != nil {
		return Release{}, err
	}
	m, err := Verify(sums, sig, s.Key)
	if err != nil {
		return Release{}, err
	}
	return m.Offer(named, s.Channel, current, Asset(s.GOOS, s.GOARCH))
}

// MaxBinary bounds a download.
const MaxBinary = 256 << 20

// Download writes the release next to exe (a temporary name in the same
// directory, so the swap is one rename) and checks its SHA-256. The caller
// removes the file if it does not install it.
func (s Source) Download(ctx context.Context, r Release, dir string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	resp, err := s.open(ctx, s.file(r.Version, r.Asset))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	pattern := ".mm-update-*"
	if strings.HasSuffix(r.Asset, ".exe") {
		pattern += ".exe" // Windows runs only .exe images
	}
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	path := f.Name()
	fail := func(err error) (string, error) {
		f.Close()
		os.Remove(path)
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, MaxBinary+1))
	if err != nil {
		return fail(err)
	}
	if n > MaxBinary {
		return fail(errors.New("release binary too large"))
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != r.SHA256 {
		return fail(fmt.Errorf("SHA-256 mismatch for %s", r.Asset))
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", err
	}
	if err := os.Chmod(path, 0o755); err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}

// FileSHA256 hashes a file.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Preflight runs "<path> version" and requires want: the binary starts on
// this machine and is the version the manifest signed.
func Preflight(ctx context.Context, path, want string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "version")
	cmd.Dir = filepath.Dir(path)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("new mm does not start: %w", err)
	}
	got := strings.TrimSpace(string(bytes.TrimSpace(out)))
	if sc := bufio.NewScanner(strings.NewReader(got)); sc.Scan() {
		got = sc.Text()
	}
	if got != want {
		return fmt.Errorf("new mm reports version %q, want %q", got, want)
	}
	return nil
}
