package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"regexp"
	"strings"
)

var (
	version  = regexp.MustCompile(`^v?[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}(-[A-Za-z0-9][A-Za-z0-9.-]{0,31})?$`)
	fileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	sha256Of = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// appReleases publishes the update feed of the Desktop app (its src/update.rs)
// under /app-releases/app. The upstream feed under /app-releases/core is a
// redirect in the Caddyfile.
func (s site) appReleases() error {
	if s.app == "" {
		return nil
	}
	versions, err := folders(s.app + "/app")
	if err != nil {
		return err
	}
	for _, v := range versions {
		if !version.MatchString(v) {
			continue
		}
		entries, err := os.ReadDir(s.app + "/app/" + v)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !fileName.MatchString(e.Name()) || !e.Type().IsRegular() {
				continue
			}
			name := "app/" + v + "/" + e.Name()
			if _, err := os.Stat(s.out + "/app-releases/" + name); err == nil {
				continue // the current package, checked by desktopRelease
			}
			if _, _, err := s.copy(s.app, name, "app-releases/"+name); err != nil {
				return err
			}
		}
	}
	// The stable addresses of the current version's installers.
	for _, name := range []string{"app/install.sh", "app/install.ps1"} {
		if _, _, err := s.copy(s.app, name, "app-releases/"+name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	latest, _, err := s.latestDesktop()
	if err != nil {
		log.Printf("app/latest.json left out: %v", err)
		return nil
	}
	return s.write("app-releases/app/latest.json", latest)
}

// folders lists the folders in dir; a missing dir has none.
func folders(dir string) ([]string, error) {
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names, err
}

type desktopManifest struct {
	Version string `json:"version"`
	Targets map[string]struct {
		SHA256 string `json:"sha256"`
	} `json:"targets"`
}

func (s site) latestDesktop() (string, desktopManifest, error) {
	var doc desktopManifest
	raw, err := read(s.app, "app/latest.json", 64<<10)
	if err != nil {
		return "", doc, err
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return "", doc, err
	}
	if !version.MatchString(doc.Version) {
		return "", doc, fmt.Errorf("invalid version %q", doc.Version)
	}
	return raw, doc, nil
}

// desktop is the current Desktop package of one platform.
type desktop struct{ Version, URL, SHA string }

const maxDesktop = 1 << 30

// desktopRelease checks the package of a platform against the manifest. The
// address is always the versioned file on this site, never the manifest's.
func (s site) desktopRelease(platform string) (desktop, error) {
	_, doc, err := s.latestDesktop()
	if err != nil {
		return desktop{}, err
	}
	want := strings.ToLower(doc.Targets[platform].SHA256)
	if !sha256Of.MatchString(want) {
		return desktop{}, errors.New("no digest in app/latest.json")
	}
	name := "app/" + doc.Version + "/herdr-app-" + platform + ".tar.gz"
	digest, size, err := s.copy(s.app, name, "app-releases/"+name)
	if err != nil {
		return desktop{}, err
	}
	if digest != want || size == 0 || size > maxDesktop {
		return desktop{}, fmt.Errorf("%s does not match app/latest.json", name)
	}
	return desktop{Version: doc.Version, URL: s.origin + "/app-releases/" + name, SHA: want}, nil
}
