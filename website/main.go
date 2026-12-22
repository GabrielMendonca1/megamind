// Command website writes the Megamind website as a folder of static files:
// the pages, the setup scripts and the checked mm and Desktop releases.
//
//	go run . -site https://megamind.example -mm /srv/mm -app /srv/app -out dist
//
// A file that fails its check is left out, and no page links to it. Publishing
// a release is copying its files and running this again.
package main

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"flag"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

//go:embed web setup mm-install
var files embed.FS

var pages = template.Must(template.ParseFS(files, "web/*.html"))

// Links and scripts carry the origin, so it is checked, never guessed.
var origin = regexp.MustCompile(`^https://[a-zA-Z0-9.-]+(:[0-9]{1,5})?$`)

// page is what every public page needs.
type page struct {
	Issuer, Path, Title, Description string
}

type site struct {
	origin string
	mm     string // folder with the mm releases; "" has none
	app    string // folder with the Desktop releases; "" has none
	out    string
	// Pins of the native installers, "<package sha256>:<manifest sha256>".
	macPin, windowsPin string
}

func main() {
	var s site
	flag.StringVar(&s.origin, "site", "", "address of the website, https://…")
	flag.StringVar(&s.mm, "mm", "", "folder with the mm releases")
	flag.StringVar(&s.app, "app", "", "folder with the Desktop releases")
	flag.StringVar(&s.out, "out", "dist", "folder to write; replaced")
	flag.StringVar(&s.macPin, "mac-installer", "", "pin of the Mac installer (native-downloads.md)")
	flag.StringVar(&s.windowsPin, "windows-installer", "", "pin of the Windows installer")
	flag.Parse()
	if err := s.publish(); err != nil {
		log.Fatal(err)
	}
}

// publish writes everything beside the current folder and then switches, so a
// failed run changes nothing.
func (s site) publish() error {
	target := filepath.Clean(s.out)
	s.out = target + ".new"
	old := target + ".old"
	if err := os.RemoveAll(s.out); err != nil {
		return err
	}
	if err := s.build(); err != nil {
		os.RemoveAll(s.out)
		return err
	}
	if err := os.RemoveAll(old); err != nil {
		return err
	}
	if err := os.Rename(target, old); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(s.out, target); err != nil {
		return err
	}
	return os.RemoveAll(old)
}

func (s site) build() error {
	if !origin.MatchString(s.origin) {
		return fmt.Errorf("-site must be an https origin, not %q", s.origin)
	}
	desktops := map[string]desktop{}
	for ext, platform := range platforms {
		d, err := s.desktopRelease(platform)
		if err != nil {
			log.Printf("Desktop for %s left out: %v", platform, err)
			continue
		}
		desktops[ext] = d
	}
	for _, step := range []func() error{
		s.assets,
		s.mmReleases,
		s.appReleases,
		func() error { return s.setup(desktops) },
		func() error { return s.pages(desktops) },
	} {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

func (s site) pages(desktops map[string]desktop) error {
	for name, p := range map[string]page{
		"home": {s.origin, "/", "Desenvolvimento multiplayer", "Trabalhe com pessoas e agentes de IA no mesmo projeto. Instale o Megamind, conecte seu agente ou entre na sua equipe."},
		"docs": {s.origin, "/docs", "Primeiros passos", "Aprenda a entrar em uma equipe, conectar um agente, trocar de computador e hospedar o Megamind."},
	} {
		if err := s.render(name+".html", name, p); err != nil {
			return err
		}
	}
	if err := s.render("404.html", "missing", nil); err != nil {
		return err
	}
	// One page per kind of visitor; the Caddyfile chooses by User-Agent.
	view := s.downloads(desktops)
	for name, preferred := range map[string]string{"baixar": "", "baixar-mac": "mac", "baixar-windows": "windows", "baixar-mobile": "mobile"} {
		view.Preferred = preferred
		if err := s.render(name+".html", "download", view); err != nil {
			return err
		}
	}
	if err := s.write("robots.txt", "User-agent: *\nAllow: /\nSitemap: "+s.origin+"/sitemap.xml\n"); err != nil {
		return err
	}
	urls := ""
	for _, path := range []string{"/", "/docs", "/baixar"} {
		urls += "<url><loc>" + s.origin + path + "</loc></url>"
	}
	return s.write("sitemap.xml", `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`+urls+"</urlset>")
}

// render writes one page. The website's pictures and styles live under /site/:
// on our domain /assets/ belongs to the server.
func (s site) render(name, tmpl string, data any) error {
	var b strings.Builder
	if err := pages.ExecuteTemplate(&b, tmpl, data); err != nil {
		return err
	}
	return s.write(name, strings.ReplaceAll(b.String(), "/assets/", "/site/"))
}

func (s site) assets() error {
	return fs.WalkDir(files, "web/assets", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := files.ReadFile(name)
		if err != nil {
			return err
		}
		return s.write("site/"+d.Name(), string(b))
	})
}

func (s site) write(name, body string) error {
	target := filepath.Join(s.out, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, []byte(body), 0o644)
}

func hash(b string) string {
	h := sha256.Sum256([]byte(b))
	return hex.EncodeToString(h[:])
}

// release opens a regular file inside dir; never a pipe, a folder or a link
// that leaves dir.
func release(dir, name string) (*os.File, os.FileInfo, error) {
	if dir == "" {
		return nil, nil, fs.ErrNotExist
	}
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
		return nil, nil, fmt.Errorf("%s is not a regular file", name)
	}
	f, err := root.Open(name)
	return f, info, err
}

// read returns a small release file.
func read(dir, name string, limit int64) (string, error) {
	f, _, err := release(dir, name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = fmt.Errorf("%s is larger than %d bytes", name, limit)
	}
	return string(b), err
}

// copy writes a release file under the output folder and returns its digest.
// It copies: a later change of the original cannot change what was checked.
func (s site) copy(dir, name, to string) (string, int64, error) {
	f, _, err := release(dir, name)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	target := filepath.Join(s.out, filepath.FromSlash(to))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", 0, err
	}
	out, err := os.Create(target)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), f)
	if closed := out.Close(); err == nil {
		err = closed
	}
	return hex.EncodeToString(h.Sum(nil)), n, err
}

func (s site) remove(name string) error {
	return os.RemoveAll(filepath.Join(s.out, filepath.FromSlash(name)))
}
