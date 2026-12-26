package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Release operations verify the OS signature and notarization offline and pin
// BOTH the package and the exact manifest independently of the release folder.
// The signing fields alone are not a trust anchor. No pin means no installer.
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

var setupTeam = regexp.MustCompile(`^[A-Z0-9]{10}$`)
var setupVersion = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})$`)

type downloadView struct {
	PublicPage
	Version                  string
	Mac, Windows, DMG        bool
	MacScript, WindowsScript bool
	Preferred                string
	NativeMac, NativeWindows string
}

// downloads is what the download page may offer: only files already written.
func (s site) downloads(desktops map[string]desktop) downloadView {
	v := downloadView{PublicPage: PublicPage{s.origin, "/baixar", "Baixar", "Baixe o Megamind para Mac ou Windows. Instale o Desktop, o Agent e o mm juntos ou escolha só o que precisa."}}
	for ext, d := range desktops {
		v.Version = d.Version // the same for both
		v.Mac = v.Mac || ext == "sh"
		v.Windows = v.Windows || ext == "ps1"
	}
	ready := func(name string) bool {
		info, err := os.Stat(filepath.Join(s.out, "app-releases", "app", v.Version, name))
		return err == nil && info.Size() > 0
	}
	v.WindowsScript = v.Windows && ready("install.ps1")
	v.MacScript = v.Mac && ready("install.sh")
	v.DMG = v.Mac && ready("Megamind.dmg")
	if v.Mac {
		v.NativeMac = s.installer(s.macPin, "macos-arm64", "sh")
	}
	if v.Windows {
		v.NativeWindows = s.installer(s.windowsPin, "windows-x64", "ps1")
	}
	return v
}

// installer publishes a pinned native installer and returns its address, or
// "" with a log line when it cannot be offered.
func (s site) installer(pin, platform, ext string) string {
	if pin == "" {
		return ""
	}
	link, err := s.checkInstaller(pin, platform, ext)
	if err != nil {
		log.Printf("Installer for %s left out: %v", platform, err)
		return ""
	}
	return link
}

func (s site) checkInstaller(pin, platform, ext string) (string, error) {
	digest, metadata, _ := strings.Cut(pin, ":")
	if !sha256Of.MatchString(digest) || !sha256Of.MatchString(metadata) {
		return "", errors.New("the pin is not <package sha256>:<manifest sha256>")
	}
	dir := "setup/" + digest + "/"
	raw, err := read(s.app, dir+"manifest.json", 16<<10)
	if err != nil {
		return "", err
	}
	var doc setupManifest
	if hash(raw) != metadata || json.Unmarshal([]byte(raw), &doc) != nil {
		return "", errors.New("the manifest is not the pinned one")
	}
	if doc.Schema != "megamind.installer.v1" || doc.Channel != "prod" || doc.Platform != platform || doc.Site != s.origin || !setupVersion.MatchString(doc.Version) || len(doc.Assistants) != 3 {
		return "", errors.New("the manifest is for something else")
	}
	suffix := ".dmg"
	switch platform {
	case "macos-arm64":
		if doc.Signing.Kind != "developer-id" || doc.Signing.Thumbprint != "" || !setupTeam.MatchString(doc.Signing.TeamID) {
			return "", errors.New("not signed with a Developer ID")
		}
	case "windows-x64":
		suffix = ".exe"
		thumb, err := hex.DecodeString(doc.Signing.Thumbprint)
		if doc.Signing.Kind != "authenticode" || doc.Signing.TeamID != "" || strings.ToUpper(doc.Signing.Thumbprint) != doc.Signing.Thumbprint || err != nil || len(thumb) != 20 {
			return "", errors.New("not signed with Authenticode")
		}
	}
	pkg := doc.Package
	if pkg.File != "Megamind-Instalador-"+doc.Version+"-"+platform+suffix || pkg.SHA256 != digest || pkg.Size <= 0 || pkg.Size > 128<<20 {
		return "", errors.New("the manifest describes another package")
	}
	// The package carries the three assistants: offer it only while they are
	// exactly the ones this site publishes.
	for _, mode := range modes {
		body, err := os.ReadFile(filepath.Join(s.out, "baixar", mode, "megamind."+ext))
		if want := doc.Assistants[mode]; err != nil || want.File != mode+"."+ext || want.SHA256 != hash(string(body)) {
			return "", fmt.Errorf("its %s assistant is not the current one", mode)
		}
	}
	link := "baixar/instalador/" + digest + "/" + pkg.File
	got, size, err := s.copy(s.app, dir+pkg.File, link)
	if err != nil {
		return "", err
	}
	if got != digest || size != pkg.Size {
		return "", errors.Join(errors.New("the package is not the pinned one"), os.RemoveAll(filepath.Join(s.out, "baixar", "instalador", digest)))
	}
	return "/" + link, nil
}
