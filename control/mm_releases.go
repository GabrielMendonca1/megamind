package main

import (
	"embed"
	"io"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
)

// go:embed patterns cannot cross module roots. embed-key.sh synchronizes these
// checked-in copies with node/install, and CI checks they are byte-identical.
//
//go:embed mm-install/install.sh mm-install/install.ps1
var mmInstallers embed.FS

var mmVersion = regexp.MustCompile(`^v?[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}(-[A-Za-z0-9][A-Za-z0-9.-]{0,31})?$`)

// Reject malformed release paths before ServeMux can redirect them to a
// canonical URL. This includes paths which clean into the release namespace.
func badMMReleasePath(p string) bool {
	canonical := path.Clean(p)
	isRelease := func(v string) bool {
		return v == "/install.sh" || v == "/install.ps1" || v == "/mm" || strings.HasPrefix(v, "/mm/")
	}
	return p != canonical && (isRelease(p) || isRelease(canonical))
}

func mmReleaseRoutes(m *http.ServeMux) {
	for _, name := range []string{"install.sh", "install.ps1"} {
		m.HandleFunc("GET /"+name, func(w http.ResponseWriter, r *http.Request) {
			raw, err := mmInstallers.ReadFile("mm-install/" + name)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			if r.Method != "HEAD" {
				_, _ = w.Write(raw)
			}
		})
	}
	m.HandleFunc("GET /mm/latest", func(w http.ResponseWriter, r *http.Request) {
		file, _, closeFile := openMMRelease("latest")
		if file == nil {
			http.NotFound(w, r)
			return
		}
		defer closeFile()
		raw, err := io.ReadAll(io.LimitReader(file, 129))
		version := strings.TrimSpace(string(raw))
		if err != nil || len(raw) > 128 || !mmVersion.MatchString(version) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		if r.Method != "HEAD" {
			_, _ = io.WriteString(w, version+"\n")
		}
	})
	m.HandleFunc("GET /mm/{version}/{file}", func(w http.ResponseWriter, r *http.Request) {
		version, name := r.PathValue("version"), r.PathValue("file")
		if !mmVersion.MatchString(version) {
			http.NotFound(w, r)
			return
		}
		switch name {
		case "SHA256SUMS", "SHA256SUMS.sig", "mm-darwin-arm64", "mm-darwin-amd64", "mm-windows-amd64.exe", "mm-windows-arm64.exe":
		default:
			http.NotFound(w, r)
			return
		}
		file, info, closeFile := openMMRelease(version + "/" + name)
		if file == nil {
			http.NotFound(w, r)
			return
		}
		defer closeFile()
		mime := "application/octet-stream"
		if name == "SHA256SUMS" {
			mime = "text/plain; charset=utf-8"
		}
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		// Versioned files are immutable; do not emit 304 or redirect bootstrap/download clients.
		req := r.Clone(r.Context())
		req.Header.Del("If-Modified-Since")
		req.Header.Del("If-None-Match")
		http.ServeContent(w, req, name, info.ModTime(), file)
	})
}

func openMMRelease(name string) (*os.File, os.FileInfo, func()) {
	return openReleaseFile(env("MM_RELEASES_DIR", "/releases"), name)
}

func openReleaseFile(dir, name string) (*os.File, os.FileInfo, func()) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, nil
	}
	// Do not open pipes or directories (which could hold a public worker open).
	info, err := root.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		root.Close()
		return nil, nil, nil
	}
	f, err := root.Open(name)
	if err != nil {
		root.Close()
		return nil, nil, nil
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(info, after) {
		f.Close()
		root.Close()
		return nil, nil, nil
	}
	return f, after, func() { f.Close(); root.Close() }
}
