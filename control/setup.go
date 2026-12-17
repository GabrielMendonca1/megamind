package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
)

// Pin both bootstrap files of the same Agent release. Each bootstrap in turn
// verifies the signed manifest and payload. Never execute a moving latest URL.
// v1.0.4 ships byte-identical bootstraps to v1.0.3: both digests are listed in
// that release's SHA256SUMS, whose Ed25519 signature verifies against the key
// embedded in the bootstraps (checked 2026-12-14). After installing, the
// assistant confirms the release with `agent overlay-status`
// ("Release: v1.0.4 (assetId …, repo GabrielMendonca1/agent)").
const agentRelease = "v1.0.4"

var bootstrapHash = map[string]string{
	"ps1": "afc05f7d804bfb92287e571c4e4b1d01f9ff6696f546c5f326c626b7c4894720",
	"sh":  "b1726f793db33ddc7dddafe244aa98db545374d535dffe58e97aacb9302a51fd",
}

// Oldest mm whose status/companies JSON the assistant understands. The mm
// bootstrap installs the site's current release; anything older is updated.
const mmMinimum = "0.3.5"

// Desktop platform per assistant: only Apple Silicon and Windows x64.
var setupPlatform = map[string]string{"sh": "macos-aarch64", "ps1": "windows-x86_64"}

// Literal script values come only from validated configuration or release files,
// never the request host, platform parameters, invitation or account.
var (
	scriptOrigin = regexp.MustCompile(`^https://[a-zA-Z0-9.-]+(:[0-9]{1,5})?$`)
	sha256Hex    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type desktopTarget struct{ Version, URL, SHA string }

const maxDesktopPackage = 1 << 30

// Cache at most one immutable file per platform. Serializing checks for
// the same platform keeps a cold download page from hashing a large file
// many times concurrently. Replacements must be checked even if the build
// retained the previous size and timestamp.
type desktopDigest struct {
	sync.Mutex
	info os.FileInfo
	sum  string
}

var desktopDigests = map[string]*desktopDigest{"macos-aarch64": {}, "windows-x86_64": {}}

// desktopRelease reads the Desktop manifest (app/latest.json) and returns the
// package for platform only when the file on disk matches the manifest
// digest. The URL is always the versioned file on this site, never a URL taken
// from the manifest.
func desktopRelease(issuer, platform string) (desktopTarget, bool) {
	f, info, closeFile := openAppRelease("app/latest.json")
	if f == nil {
		return desktopTarget{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, 65537))
	closeFile()
	var doc struct {
		Version string `json:"version"`
		Targets map[string]struct {
			SHA256 string `json:"sha256"`
		} `json:"targets"`
	}
	if err != nil || info.Size() > 65536 || len(raw) > 65536 || json.Unmarshal(raw, &doc) != nil || !mmVersion.MatchString(doc.Version) {
		return desktopTarget{}, false
	}
	want := strings.ToLower(doc.Targets[platform].SHA256)
	if !sha256Hex.MatchString(want) {
		return desktopTarget{}, false
	}
	name := "app/" + doc.Version + "/herdr-app-" + platform + ".tar.gz"
	pkg, pkgInfo, closePkg := openAppRelease(name)
	if pkg == nil {
		return desktopTarget{}, false
	}
	defer closePkg()
	if pkgInfo.Size() == 0 || pkgInfo.Size() > maxDesktopPackage {
		return desktopTarget{}, false
	}
	cache := desktopDigests[platform]
	if cache == nil {
		return desktopTarget{}, false
	}
	cache.Lock()
	defer cache.Unlock()
	if cache.info == nil || !os.SameFile(cache.info, pkgInfo) || cache.info.Size() != pkgInfo.Size() || !cache.info.ModTime().Equal(pkgInfo.ModTime()) {
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(pkg, maxDesktopPackage+1))
		if err != nil || n != pkgInfo.Size() {
			return desktopTarget{}, false
		}
		cache.info, cache.sum = pkgInfo, hex.EncodeToString(h.Sum(nil))
	}
	if cache.sum != want {
		return desktopTarget{}, false
	}
	return desktopTarget{Version: doc.Version, URL: issuer + "/app-releases/" + name, SHA: want}, true
}

func (s *site) setupRoutes(m *http.ServeMux) {
	for _, ext := range []string{"ps1", "sh"} {
		for _, mode := range []string{"completo", "terminal", "agente"} {
			m.HandleFunc("GET /baixar/"+mode+"/megamind."+ext, func(w http.ResponseWriter, r *http.Request) {
				if !scriptOrigin.MatchString(s.issuer) {
					fail(503, "setup_unavailable", "Unsupported installer origin")
				}
				body := s.setupBody(mode, ext)
				if body == "" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Disposition", `attachment; filename="megamind.`+ext+`"`)
				if r.Method != "HEAD" {
					io.WriteString(w, body)
				}
			})
		}
	}
}

func (s *site) setupBody(mode, ext string) string {
	if !scriptOrigin.MatchString(s.issuer) {
		return ""
	}
	script, err := webFiles.ReadFile("web/setup/megamind." + ext)
	must(err)
	mm, err := mmInstallers.ReadFile("mm-install/install." + ext)
	must(err)
	var desktop desktopTarget
	if mode == "completo" {
		var ok bool
		if desktop, ok = desktopRelease(s.issuer, setupPlatform[ext]); !ok {
			return ""
		}
	}
	return strings.NewReplacer(
		"@SITE@", s.issuer, "@MODE@", mode,
		"@MM_SHA@", hash(string(mm)), "@MM_MIN@", mmMinimum,
		"@AGENT_TAG@", agentRelease, "@AGENT_SHA@", bootstrapHash[ext],
		"@DESKTOP_URL@", desktop.URL, "@DESKTOP_SHA@", desktop.SHA, "@DESKTOP_VERSION@", desktop.Version,
	).Replace(string(script))
}
