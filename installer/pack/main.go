// Command pack stages the Megamind setup assistants into the native installer
// and writes the release manifest. It never signs, uploads or publishes.
//
//	pack stage   --channel dev|prod --platform P --version V --site URL (--fetch | --from DIR) [--pins FILE] --out DIR
//	pack release --stage DIR --package FILE --signing-kind K [--team-id ID] [--thumbprint HEX]
//	pack check   --dir DIR        (validates a release directory)
//	pack ux      --file ux.json   (validates the shared UX table)
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "stage":
		err = stageCmd(os.Args[2:])
	case "release":
		err = releaseCmd(os.Args[2:])
	case "check":
		err = checkCmd(os.Args[2:])
	case "ux":
		err = uxCmd(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "pack:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: pack stage|release|check|ux [flags]")
	os.Exit(2)
}

type stageOpts struct {
	channel, platform, version, site, from, pins, out string
	fetch                                             bool
	client                                            *http.Client
}

func stageCmd(args []string) error {
	var o stageOpts
	fs := flag.NewFlagSet("stage", flag.ContinueOnError)
	fs.StringVar(&o.channel, "channel", "", "dev or prod")
	fs.StringVar(&o.platform, "platform", "", "macos-arm64 or windows-x64")
	fs.StringVar(&o.version, "version", "", "installer version")
	fs.StringVar(&o.site, "site", "", "site origin the assistants were rendered for")
	fs.StringVar(&o.from, "from", "", "directory with <mode>/megamind.<ext> already downloaded")
	fs.BoolVar(&o.fetch, "fetch", false, "download from <site>/baixar/<mode>/megamind.<ext>")
	fs.StringVar(&o.pins, "pins", "", "expected sha256 file (required for prod)")
	fs.StringVar(&o.out, "out", "", "output directory (must not exist)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	_, err := stage(o)
	return err
}

func stage(o stageOpts) (*Manifest, error) {
	if o.channel != "dev" && o.channel != "prod" {
		return nil, errors.New("--channel must be dev or prod")
	}
	ext, ok := platforms[o.platform]
	if !ok {
		return nil, errors.New("--platform must be macos-arm64 or windows-x64")
	}
	if o.fetch == (o.from != "") {
		return nil, errors.New("use exactly one of --fetch or --from")
	}
	if o.out == "" {
		return nil, errors.New("--out required")
	}
	if err := checkSite(o.site, o.channel); err != nil {
		return nil, err
	}
	// Production pins are reviewed inputs: never trust whatever the server
	// returns at build time.
	if o.channel == "prod" && o.pins == "" {
		return nil, errors.New("prod requires --pins with the reviewed sha256 of each assistant")
	}
	var pins map[string]string
	if o.pins != "" {
		b, err := os.ReadFile(o.pins)
		if err != nil {
			return nil, err
		}
		if pins, err = parsePins(b, o.platform); err != nil {
			return nil, err
		}
	}
	m := &Manifest{Schema: manifestSchema, Channel: o.channel, Platform: o.platform, Version: o.version, Site: o.site, Assistants: map[string]Assistant{}}
	bodies := map[string][]byte{}
	for _, mode := range modes {
		var body []byte
		var err error
		if o.fetch {
			body, err = download(o.client, o.site+"/baixar/"+mode+"/megamind."+ext)
		} else {
			body, err = readLimited(filepath.Join(o.from, mode, "megamind."+ext))
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", mode, err)
		}
		if err := checkAssistant(o.platform, o.site, body); err != nil {
			return nil, fmt.Errorf("%s: %w", mode, err)
		}
		h := sum(body)
		if pins != nil && pins[mode] != h {
			return nil, fmt.Errorf("%s: sha256 %s does not match pinned %s", mode, h, pins[mode])
		}
		bodies[mode] = body
		m.Assistants[mode] = Assistant{File: mode + "." + ext, SHA256: h}
	}
	if err := m.validate(false); err != nil {
		return nil, err
	}
	if err := os.Mkdir(o.out, 0o755); err != nil {
		return nil, err
	}
	for _, mode := range modes {
		if err := os.WriteFile(filepath.Join(o.out, m.Assistants[mode].File), bodies[mode], 0o644); err != nil {
			return nil, err
		}
	}
	return m, os.WriteFile(filepath.Join(o.out, "manifest.json"), encodeManifest(m), 0o644)
}

func readLimited(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, int64(maxAssistant)+1))
}

func download(c *http.Client, rawURL string) ([]byte, error) {
	if c == nil {
		c = &http.Client{Timeout: 60 * time.Second}
	}
	cc := *c
	// Redirects may only stay on https and on the same host.
	cc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || req.URL.Host != via[0].URL.Host || len(via) > 3 {
			return errors.New("redirect refused")
		}
		return nil
	}
	resp, err := cc.Get(rawURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("GET %s: %s", rawURL, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, int64(maxAssistant)+1))
}

func releaseCmd(args []string) error {
	fs := flag.NewFlagSet("release", flag.ContinueOnError)
	stageDir := fs.String("stage", "", "staged directory with manifest.json")
	pkg := fs.String("package", "", "built package; manifest.json and SHA256SUMS are written next to it")
	kind := fs.String("signing-kind", "", "developer-id, authenticode, adhoc or none")
	team := fs.String("team-id", "", "Apple team id (prod mac)")
	thumb := fs.String("thumbprint", "", "certificate SHA1 thumbprint (prod windows)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return release(*stageDir, *pkg, Signing{Kind: *kind, TeamID: *team, Thumbprint: strings.ToUpper(*thumb)})
}

func release(stageDir, pkg string, s Signing) error {
	b, err := os.ReadFile(filepath.Join(stageDir, "manifest.json"))
	if err != nil {
		return err
	}
	m, err := decodeManifest(b, false)
	if err != nil {
		return fmt.Errorf("staged manifest: %w", err)
	}
	if err := verifyStaged(stageDir, m); err != nil {
		return err
	}
	data, err := os.ReadFile(pkg)
	if err != nil {
		return err
	}
	m.Package = &Package{File: filepath.Base(pkg), SHA256: sum(data), Size: int64(len(data))}
	m.Signing = &s
	if err := m.validate(true); err != nil {
		return err
	}
	dir := filepath.Dir(pkg)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), encodeManifest(m), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(m.Package.SHA256+"  "+m.Package.File+"\n"), 0o644)
}

func verifyStaged(dir string, m *Manifest) error {
	for _, mode := range modes {
		a := m.Assistants[mode]
		b, err := readLimited(filepath.Join(dir, a.File))
		if err != nil {
			return err
		}
		if sum(b) != a.SHA256 {
			return fmt.Errorf("staged %s changed after staging", a.File)
		}
	}
	return nil
}

func checkCmd(args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	dir := fs.String("dir", "", "release directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	m, err := checkRelease(*dir)
	if err == nil {
		fmt.Printf("ok %s %s %s %s\n", m.Channel, m.Platform, m.Package.File, m.Package.SHA256)
	}
	return err
}

// checkRelease validates a release directory as the coordination will read
// it: manifest schema, package hash and size, and SHA256SUMS agreement.
func checkRelease(dir string) (*Manifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	m, err := decodeManifest(b, true)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, m.Package.File))
	if err != nil {
		return nil, err
	}
	if sum(data) != m.Package.SHA256 || int64(len(data)) != m.Package.Size {
		return nil, errors.New("package does not match manifest")
	}
	sums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		return nil, err
	}
	if string(sums) != m.Package.SHA256+"  "+m.Package.File+"\n" {
		return nil, errors.New("SHA256SUMS does not match manifest")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	want := []string{m.Package.File, "SHA256SUMS", "manifest.json"}
	sort.Strings(want)
	if strings.Join(names, "\n") != strings.Join(want, "\n") {
		return nil, fmt.Errorf("unexpected files in release dir: %v", names)
	}
	return m, nil
}
