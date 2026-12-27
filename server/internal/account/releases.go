package account

import (
	"embed"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Installing mm from this server: the installers, and the mm releases the
// operator put in the MEGAMIND_MM_RELEASES folder (docs/mm-releases.md):
//
//	latest                  the current version, one line
//	<version>/SHA256SUMS    signed list, and the binaries
//
// The installers check the signature, so the folder needs no trust.

// go:embed cannot leave the module. node/release/apply.sh writes these copies,
// and a test there checks them.
//
//go:embed mm-install/install.sh mm-install/install.ps1
var mmInstallers embed.FS

// The installers download from the project's GitHub releases, and know no
// server (node/release).
var installerReleases = regexp.MustCompile(`'[^'\n]*' # MM_RELEASES`)

const installerServer = "'' # MM_SERVER"

var mmVersion = regexp.MustCompile(`^v?[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}(-[A-Za-z0-9][A-Za-z0-9.-]{0,31})?$`)

// badReleasePath: installers and updaters follow no redirect, so a path that
// ServeMux would correct with one is refused before it gets there.
func badReleasePath(p string) bool {
	canonical := path.Clean(p)
	isRelease := func(v string) bool {
		return v == "/install.sh" || v == "/install.ps1" || v == "/mm" || strings.HasPrefix(v, "/mm/")
	}
	return p != canonical && (isRelease(p) || isRelease(canonical))
}

func (s *Server) releaseRoutes(m *http.ServeMux) {
	for _, name := range []string{"install.sh", "install.ps1"} {
		m.HandleFunc("GET /"+name, func(w http.ResponseWriter, r *http.Request) {
			raw, err := mmInstallers.ReadFile("mm-install/" + name)
			must(err)
			text := string(raw)
			// An mm installed from here signs in here. With releases in the
			// folder, the installation needs no other address.
			text = strings.Replace(text, installerServer, "'"+s.URL+"' # MM_SERVER", 1)
			if s.latestMM() != "" {
				text = installerReleases.ReplaceAllLiteralString(text, "'"+s.URL+"/mm' # MM_RELEASES")
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			_, _ = io.WriteString(w, text)
		})
	}
	m.HandleFunc("GET /mm/latest", func(w http.ResponseWriter, r *http.Request) {
		version := s.latestMM()
		if version == "" {
			notFound()
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, version+"\n")
	})
	m.HandleFunc("GET /mm/{version}/{file}", func(w http.ResponseWriter, r *http.Request) {
		version, name := r.PathValue("version"), r.PathValue("file")
		kind := "application/octet-stream"
		switch name {
		case "SHA256SUMS":
			kind = "text/plain; charset=utf-8"
		case "SHA256SUMS.sig", "mm-darwin-arm64", "mm-darwin-amd64", "mm-linux-arm64", "mm-linux-amd64", "mm-windows-amd64.exe", "mm-windows-arm64.exe":
		default:
			notFound()
		}
		if !mmVersion.MatchString(version) {
			notFound()
		}
		defer admit(s.downloadSlots)()
		f, info, err := openRelease(s.MMReleases, filepath.Join(version, name))
		if err != nil {
			notFound()
		}
		defer f.Close()
		// A binary on a slow line takes longer than a page.
		control := http.NewResponseController(w)
		_ = control.SetWriteDeadline(time.Now().Add(15 * time.Minute))
		w.Header().Set("Content-Type", kind)
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		// Installers expect the body, never a 304.
		r = r.Clone(r.Context())
		r.Header.Del("If-Modified-Since")
		r.Header.Del("If-None-Match")
		http.ServeContent(w, r, name, info.ModTime(), f)
	})
}

// latestMM is the version in the "latest" file, or "".
func (s *Server) latestMM() string {
	f, _, err := openRelease(s.MMReleases, "latest")
	if err != nil {
		return ""
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 129))
	version := strings.TrimSpace(string(raw))
	if err != nil || len(raw) > 128 || !mmVersion.MatchString(version) {
		return ""
	}
	return version
}

// openRelease opens a regular file inside dir: never a pipe, a folder or a
// link that leaves dir.
func openRelease(dir, name string) (*os.File, os.FileInfo, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	info, err := root.Stat(name)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, os.ErrInvalid
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, nil, err
	}
	if after, err := f.Stat(); err != nil || !os.SameFile(info, after) {
		f.Close()
		return nil, nil, os.ErrInvalid
	}
	return f, info, nil
}
