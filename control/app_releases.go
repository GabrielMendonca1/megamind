package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
)

// Update feed for the Megamind desktop app (megamind-app src/update.rs), served
// under the base URL https://<site>/app-releases. Only the app channel is
// published here; core/* is redirected to the upstream Herdr feed.
const (
	appReleasesPrefix  = "/app-releases"
	appReleasesCoreURL = "https://releases.herdr.dev/core/"
)

var (
	appReleaseFile = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	appCoreSuffix  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~-]*(/[A-Za-z0-9][A-Za-z0-9._~-]*)*$`)
)

// Like badMMReleasePath: reject non-canonical paths in (or cleaning into) the
// feed namespace before ServeMux can redirect them.
func badAppReleasePath(p string) bool {
	canonical := path.Clean(p)
	isRelease := func(v string) bool {
		return v == appReleasesPrefix || strings.HasPrefix(v, appReleasesPrefix+"/")
	}
	return p != canonical && (isRelease(p) || isRelease(canonical))
}

func appReleaseRoutes(m *http.ServeMux) {
	m.HandleFunc("GET "+appReleasesPrefix+"/app/latest.json", func(w http.ResponseWriter, r *http.Request) {
		file, _, closeFile := openAppRelease("app/latest.json")
		if file == nil {
			http.NotFound(w, r)
			return
		}
		defer closeFile()
		const max = 64 << 10
		raw, err := io.ReadAll(io.LimitReader(file, max+1))
		var doc struct {
			Version string `json:"version"`
		}
		if err != nil || len(raw) > max || json.Unmarshal(raw, &doc) != nil || !mmVersion.MatchString(doc.Version) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-cache")
		if r.Method != "HEAD" {
			_, _ = w.Write(raw)
		}
	})
	// The installers' stable URLs (curl … | sh, irm … | iex): copies of the current version's.
	for name, mime := range map[string]string{"install.sh": "text/x-shellscript; charset=utf-8", "install.ps1": "text/plain; charset=utf-8"} {
		m.HandleFunc("GET "+appReleasesPrefix+"/app/"+name, func(w http.ResponseWriter, r *http.Request) {
			file, info, closeFile := openAppRelease("app/" + name)
			if file == nil {
				http.NotFound(w, r)
				return
			}
			defer closeFile()
			w.Header().Set("Content-Type", mime)
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeContent(w, r, name, info.ModTime(), file)
		})
	}
	m.HandleFunc("GET "+appReleasesPrefix+"/app/{version}/{file}", func(w http.ResponseWriter, r *http.Request) {
		version, name := r.PathValue("version"), r.PathValue("file")
		if !mmVersion.MatchString(version) || !appReleaseFile.MatchString(name) {
			http.NotFound(w, r)
			return
		}
		file, info, closeFile := openAppRelease("app/" + version + "/" + name)
		if file == nil {
			http.NotFound(w, r)
			return
		}
		defer closeFile()
		mime := "application/octet-stream"
		switch {
		case strings.HasSuffix(name, ".json"):
			mime = "application/json"
		case strings.HasSuffix(name, ".md"):
			mime = "text/markdown; charset=utf-8"
		case strings.HasSuffix(name, ".tar.gz"):
			mime = "application/gzip"
		}
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		// Versioned files are immutable; do not emit 304 to update clients.
		req := r.Clone(r.Context())
		req.Header.Del("If-Modified-Since")
		req.Header.Del("If-None-Match")
		http.ServeContent(w, req, name, info.ModTime(), file)
	})
	m.HandleFunc("GET "+appReleasesPrefix+"/core/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		suffix := strings.TrimPrefix(r.URL.EscapedPath(), appReleasesPrefix+"/core/")
		// Every segment starts with an alphanumeric: no ".", "..", "%2f" or empty segments.
		if !appCoreSuffix.MatchString(suffix) {
			http.NotFound(w, r)
			return
		}
		target := appReleasesCoreURL + suffix
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusFound)
	})
}

func openAppRelease(name string) (*os.File, os.FileInfo, func()) {
	return openReleaseFile(env("APP_RELEASES_DIR", "/app-releases"), name)
}
