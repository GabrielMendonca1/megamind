package main

import (
	"regexp"
	"strings"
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

// First mm with the sync and doctor commands the assistant uses. The mm
// bootstrap installs the current release; anything older is updated.
const mmMinimum = "0.3.7"

// Desktop platform per assistant: only Apple Silicon and Windows x64.
var platforms = map[string]string{"sh": "macos-aarch64", "ps1": "windows-x86_64"}

var modes = []string{"completo", "terminal", "agente"}

// setup writes /baixar/<mode>/megamind.<ext>, the mm installer they run and the
// native installers.
func (s site) setup(desktops map[string]desktop) error {
	for ext := range platforms {
		mm, err := s.mmInstaller(ext)
		if err != nil {
			return err
		}
		if err := s.write("baixar/mm/install."+ext, mm); err != nil {
			return err
		}
		for _, mode := range modes {
			body, err := s.assistant(mode, ext, desktops)
			if err != nil {
				return err
			}
			if body == "" {
				continue
			}
			if err := s.write("baixar/"+mode+"/megamind."+ext, body); err != nil {
				return err
			}
		}
	}
	return nil
}

// mmReleases is the line of the mm installers that names the project's releases.
var mmReleases = regexp.MustCompile(`'(https://[^'\n]*)' # MM_RELEASES`)

// mmInstaller is mm's installer for this site's server: it downloads from the
// project's releases, whatever the server offers itself. The setup scripts run
// it only if it has this digest.
func (s site) mmInstaller(ext string) (string, error) {
	b, err := files.ReadFile("mm-install/install." + ext)
	return strings.Replace(string(b), "'' # MM_SERVER", "'"+s.origin+"' # MM_SERVER", 1), err
}

// assistant is the setup script of a mode; "" when its Desktop is missing.
// Literal values come only from the checked origin and release files.
func (s site) assistant(mode, ext string, desktops map[string]desktop) (string, error) {
	d, ok := desktops[ext]
	if mode == "completo" && !ok {
		return "", nil
	}
	if mode != "completo" {
		d = desktop{}
	}
	script, err := files.ReadFile("setup/megamind." + ext)
	if err != nil {
		return "", err
	}
	mm, err := s.mmInstaller(ext)
	if err != nil {
		return "", err
	}
	return strings.NewReplacer(
		"@SITE@", s.origin, "@MODE@", mode,
		"@MM_SHA@", hash(mm), "@MM_MIN@", mmMinimum, "@MM_RELEASES@", mmReleases.FindStringSubmatch(mm)[1],
		"@AGENT_TAG@", agentRelease, "@AGENT_SHA@", bootstrapHash[ext],
		"@DESKTOP_URL@", d.URL, "@DESKTOP_SHA@", d.SHA, "@DESKTOP_VERSION@", d.Version,
	).Replace(string(script)), nil
}
