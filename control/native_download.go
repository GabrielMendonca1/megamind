package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
)

// Release operations verify the OS signature and notarization offline and pin
// BOTH the package and the exact manifest independently of the read-only mount.
// The signing fields alone are not a trust anchor. No pin means no native URL.
type setupFile struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size,omitempty"`
}
type setupManifest struct {
	Schema     string               `json:"schema"`
	Version    string               `json:"version"`
	Channel    string               `json:"channel"`
	Platform   string               `json:"platform"`
	Site       string               `json:"site"`
	Assistants map[string]setupFile `json:"assistants"`
	Package    setupFile            `json:"package"`
	Signing    struct {
		Kind       string `json:"kind"`
		TeamID     string `json:"team_id"`
		Thumbprint string `json:"thumbprint"`
	} `json:"signing"`
}
type nativeSetup struct {
	doc      setupManifest
	ext      string
	verified os.FileInfo
}

var setupTeam = regexp.MustCompile(`^[A-Z0-9]{10}$`)
var setupVersion = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})$`)

func loadNativeSetup(variable, platform, issuer string) nativeSetup {
	pin := os.Getenv(variable)
	if pin == "" {
		return nativeSetup{}
	}
	if p, ok := verifyNativeSetup(pin, platform, issuer); ok {
		return p
	}
	log.Printf("Native installer %s disabled: check %s and immutable files", platform, variable)
	return nativeSetup{}
}

func verifyNativeSetup(pin, platform, issuer string) (nativeSetup, bool) {
	var empty nativeSetup
	digest, metadata, ok := strings.Cut(pin, ":")
	raw, err := hex.DecodeString(digest)
	if !ok || err != nil || len(raw) != sha256.Size || hex.EncodeToString(raw) != digest {
		return empty, false
	}
	mf, info, done := openAppRelease("setup/" + digest + "/manifest.json")
	if mf == nil {
		return empty, false
	}
	defer done()
	const maxManifest = 16 << 10
	if info.Size() > maxManifest {
		return empty, false
	}
	b, err := io.ReadAll(io.LimitReader(mf, maxManifest+1))
	var doc setupManifest
	if err != nil || int64(len(b)) != info.Size() || hash(string(b)) != metadata || json.Unmarshal(b, &doc) != nil {
		return empty, false
	}
	if doc.Schema != "megamind.installer.v1" || doc.Channel != "prod" || doc.Platform != platform || doc.Site != issuer || !setupVersion.MatchString(doc.Version) || len(doc.Assistants) != 3 {
		return empty, false
	}
	var suffix, ext string
	switch platform {
	case "macos-arm64":
		if doc.Signing.Kind != "developer-id" || doc.Signing.Thumbprint != "" || !setupTeam.MatchString(doc.Signing.TeamID) {
			return empty, false
		}
		suffix, ext = ".dmg", "sh"
	case "windows-x64":
		thumb, err := hex.DecodeString(doc.Signing.Thumbprint)
		if doc.Signing.Kind != "authenticode" || doc.Signing.TeamID != "" || strings.ToUpper(doc.Signing.Thumbprint) != doc.Signing.Thumbprint || err != nil || len(thumb) != 20 {
			return empty, false
		}
		suffix, ext = ".exe", "ps1"
	default:
		return empty, false
	}
	pkg := doc.Package
	if pkg.File != "Megamind-Instalador-"+doc.Version+"-"+platform+suffix || pkg.SHA256 != digest || pkg.Size <= 0 || pkg.Size > 128<<20 {
		return empty, false
	}
	p := nativeSetup{doc: doc, ext: ext}
	f, st, closeFile := openAppRelease(p.file())
	if f == nil {
		return empty, false
	}
	defer closeFile()
	if st.Size() != pkg.Size {
		return empty, false
	}
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(f, pkg.Size+1)); err != nil || n != pkg.Size || hex.EncodeToString(h.Sum(nil)) != digest {
		return empty, false
	}
	p.verified = st
	return p, true
}
func (p nativeSetup) file() string { return "setup/" + p.doc.Package.SHA256 + "/" + p.doc.Package.File }
func (p nativeSetup) url() string {
	return "/baixar/instalador/" + p.doc.Package.SHA256 + "/" + p.doc.Package.File
}

// Check the published assistants, including the selected release, on every
// lookup: an operator can change the Desktop channel without restarting control.
func (p nativeSetup) available(s *site, info os.FileInfo) bool {
	if info == nil || p.verified == nil || !os.SameFile(info, p.verified) || info.Size() != p.verified.Size() || !info.ModTime().Equal(p.verified.ModTime()) {
		return false
	}
	for _, mode := range []string{"completo", "terminal", "agente"} {
		want := p.doc.Assistants[mode]
		body := s.setupBody(mode, p.ext)
		if body == "" || want.File != mode+"."+p.ext || want.SHA256 != hash(body) {
			return false
		}
	}
	return true
}
func (p nativeSetup) link(s *site) string {
	if p.verified == nil {
		return ""
	}
	f, info, done := openAppRelease(p.file())
	if f == nil {
		return ""
	}
	defer done()
	if !p.available(s, info) {
		return ""
	}
	return p.url()
}
func (p nativeSetup) register(m *http.ServeMux, s *site) {
	if p.verified == nil {
		return
	}
	m.HandleFunc("GET "+p.url(), func(w http.ResponseWriter, r *http.Request) {
		f, info, done := openAppRelease(p.file())
		if f == nil {
			http.NotFound(w, r)
			return
		}
		defer done()
		if !p.available(s, info) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="`+p.doc.Package.File+`"`)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("ETag", `"`+p.doc.Package.SHA256+`"`)
		http.ServeContent(w, r, p.doc.Package.File, info.ModTime(), f)
	})
}
func (s *site) downloadRoutes(m *http.ServeMux) {
	mac := loadNativeSetup("CONTROL_SETUP_MAC_PIN", "macos-arm64", s.issuer)
	win := loadNativeSetup("CONTROL_SETUP_WINDOWS_PIN", "windows-x64", s.issuer)
	mac.register(m, s)
	win.register(m, s)
	m.HandleFunc("GET /baixar", func(w http.ResponseWriter, r *http.Request) {
		v := availableDownloads()
		v.PublicPage = PublicPage{s.issuer, "/baixar", "Baixar", "Baixe o Megamind para Mac ou Windows. Instale o Desktop, o Agent e o mm juntos ou escolha só o que precisa."}
		if v.Mac {
			v.NativeMac = mac.link(s)
		}
		if v.Windows {
			v.NativeWindows = win.link(s)
		}
		serveDownloadPage(w, r, v)
	})
}
