package update

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"megamind/node/internal/fake"
	"megamind/node/release"
)

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"0.3.7", "0.3.7", 0}, {"v0.3.7", "0.3.7", 0}, {"0.3.8", "0.3.7", 1}, {"0.4.0", "0.3.99", 1},
		{"1.0.0", "0.99.99", 1}, {"0.3.10", "0.3.9", 1}, {"0.4.0-rc.1", "0.4.0", -1}, {"0.4.0-rc.2", "0.4.0-rc.1", 1},
		{"0.4.0-rc.10", "0.4.0-rc.9", 1}, {"0.4.0-1", "0.4.0-rc", -1}, {"0.4.0-rc.1", "0.4.0-rc", 1},
	} {
		got, ok := Compare(c.a, c.b)
		if !ok || got != c.want {
			t.Errorf("Compare(%s, %s) = %d %v, want %d", c.a, c.b, got, ok, c.want)
		}
		if back, _ := Compare(c.b, c.a); back != -c.want {
			t.Errorf("Compare(%s, %s) is not antisymmetric", c.b, c.a)
		}
	}
	for _, dev := range []string{"dev", "", "0.3", "0.3.7-12-gabc1234-dirty+x", "latest"} {
		if Newer("9.9.9", dev) || Newer(dev, "0.0.1") {
			t.Errorf("an invalid version %q took part in an update", dev)
		}
	}
}

func TestAsset(t *testing.T) {
	for goos, want := range map[string]string{"darwin/arm64": "mm-darwin-arm64", "darwin/amd64": "mm-darwin-amd64", "windows/amd64": "mm-windows-amd64.exe", "windows/arm64": "mm-windows-arm64.exe", "linux/arm64": "mm-linux-arm64", "linux/amd64": "mm-linux-amd64", "freebsd/amd64": "", "windows/386": ""} {
		os, arch, _ := strings.Cut(goos, "/")
		if got := Asset(os, arch); got != want {
			t.Errorf("Asset(%s) = %q, want %q", goos, got, want)
		}
	}
}

// A production build reads only the origin in node/release, under its key.
func TestProductionSource(t *testing.T) {
	c, ok := Configured("production")
	if Asset(runtime.GOOS, runtime.GOARCH) == "" {
		if ok {
			t.Fatal("updates where there is no release")
		}
		return
	}
	if !ok || c.Source.Origin != release.Origin() || !c.Source.Key.Equal(ReleaseKey()) || c.Source.Channel != "production" {
		t.Fatalf("production source %+v", c.Source)
	}
	if ReleaseKey().N.BitLen() != 3072 {
		t.Fatal("not RSA-3072")
	}
}

var bins = map[string][]byte{"mm-darwin-arm64": []byte("mac"), "mm-windows-amd64.exe": []byte("win")}

func signed(t *testing.T, version, channel string) (Manifest, *rsa.PrivateKey, []byte, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	must(t, err)
	sums := fake.Sums(version, channel, bins)
	sig := fake.Sign(key, sums)
	m, err := Verify(sums, sig, &key.PublicKey)
	must(t, err)
	return m, key, sums, sig
}

func TestVerifyManifest(t *testing.T) {
	m, key, sums, sig := signed(t, "0.4.0", "production")
	if m.Version != "0.4.0" || m.Channel != "production" || len(m.Files) != 2 {
		t.Fatalf("manifest %+v", m)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 3072)
	if _, err := Verify(sums, sig, &other.PublicKey); err == nil {
		t.Fatal("accepted a signature by another key")
	}
	tampered := bytes.Replace(sums, []byte("0.4.0"), []byte("0.4.1"), 1)
	if _, err := Verify(tampered, sig, &key.PublicKey); err == nil {
		t.Fatal("accepted a changed manifest")
	}
	bad := append([]byte{}, sig...)
	bad[10] ^= 1
	if _, err := Verify(sums, bad, &key.PublicKey); err == nil {
		t.Fatal("accepted a corrupted signature")
	}
	small, _ := rsa.GenerateKey(rand.Reader, 2048)
	if _, err := Verify(sums, fake.Sign(small, sums), &small.PublicKey); err == nil {
		t.Fatal("accepted a key under 3072 bits")
	}
	for _, body := range []string{
		"version 0.4.0\nchannel production\n", // no files
		"version 0.4.0\nchannel beta\n" + strings.Repeat("a", 64) + "  mm-darwin-arm64\n",
		"version 0.4\nchannel production\n" + strings.Repeat("a", 64) + "  mm-darwin-arm64\n",
		"version 0.4.0\nchannel production\n" + strings.Repeat("A", 64) + "  mm-darwin-arm64\n",
		"version 0.4.0\nchannel production\n" + strings.Repeat("a", 64) + " mm-darwin-arm64\n",
		"version 0.4.0\nchannel production\n" + strings.Repeat("a", 64) + "  mm-darwin-arm64\n" + strings.Repeat("b", 64) + "  mm-darwin-arm64\n",
		"version 0.4.0\nchannel production\n" + strings.Repeat("a", 64) + "  mm-darwin-arm64",
	} {
		if _, err := Verify([]byte(body), fake.Sign(key, []byte(body)), &key.PublicKey); err == nil {
			t.Errorf("accepted a malformed manifest %q", body)
		}
	}
}

func TestOfferRules(t *testing.T) {
	m, _, _, _ := signed(t, "0.4.0", "production")
	r, err := m.Offer("0.4.0", "production", "0.3.7", "mm-darwin-arm64")
	if err != nil || r.Version != "0.4.0" || r.Asset != "mm-darwin-arm64" || r.SHA256 != m.Files["mm-darwin-arm64"] {
		t.Fatalf("offer %+v %v", r, err)
	}
	for name, c := range map[string]struct{ named, channel, current, asset string }{
		"downgrade":        {"0.4.0", "production", "0.5.0", "mm-darwin-arm64"},
		"same version":     {"0.4.0", "production", "0.4.0", "mm-darwin-arm64"},
		"dev build":        {"0.4.0", "production", "dev", "mm-darwin-arm64"},
		"wrong platform":   {"0.4.0", "production", "0.3.7", "mm-darwin-amd64"},
		"no platform":      {"0.4.0", "production", "0.3.7", ""},
		"other channel":    {"0.4.0", "testing", "0.3.7", "mm-darwin-arm64"},
		"latest disagrees": {"0.4.1", "production", "0.3.7", "mm-darwin-arm64"},
	} {
		if _, err := m.Offer(c.named, c.channel, c.current, c.asset); err == nil {
			t.Errorf("%s: offered", name)
		}
	}
}

func source(rel *fake.Releases, goos, goarch string) Source {
	key := rel.Key.PublicKey
	return Source{Origin: rel.Origin(), Key: &key, Channel: "testing", HTTP: rel.Client(), GOOS: goos, GOARCH: goarch}
}

func TestCheckAndDownload(t *testing.T) {
	rel := fake.NewReleases()
	defer rel.Close()
	ctx := context.Background()
	src := source(rel, "darwin", "arm64")
	if _, err := src.Check(ctx, "0.3.7"); err == nil {
		t.Fatal("no release, still an offer")
	}
	rel.Publish("0.3.7", "testing", bins)
	if _, err := src.Check(ctx, "0.3.7"); !errors.Is(err, ErrUpToDate) {
		t.Fatalf("same version: %v", err)
	}
	if _, err := src.Check(ctx, "0.4.0"); !errors.Is(err, ErrUpToDate) {
		t.Fatalf("older latest must be no update (never downgrade): %v", err)
	}
	rel.Publish("0.4.0", "testing", bins)
	r, err := src.Check(ctx, "0.3.7")
	if err != nil || r.Version != "0.4.0" {
		t.Fatalf("check: %+v %v", r, err)
	}
	if _, err := source(rel, "freebsd", "amd64").Check(ctx, "0.3.7"); err == nil || !strings.Contains(err.Error(), "platform") {
		t.Fatalf("freebsd has no release binary: %v", err)
	}
	prod := src
	prod.Channel = "production"
	if _, err := prod.Check(ctx, "0.3.7"); err == nil || !strings.Contains(err.Error(), "channel") {
		t.Fatalf("a production build took a testing release: %v", err)
	}
	dir := t.TempDir()
	path, err := src.Download(ctx, r, dir)
	must(t, err)
	if got, _ := os.ReadFile(path); string(got) != "mac" || filepath.Dir(path) != dir {
		t.Fatalf("downloaded %q to %s", got, path)
	}
	os.Remove(path)

	// A binary that does not match the signed hash is refused and removed.
	rel.Put("0.4.0", "mm-darwin-arm64", []byte("evil"))
	if _, err := src.Download(ctx, r, dir); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("bad hash: %v", err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("a refused download stayed on disk: %v", left)
	}
	// An older signed release under a newer name is refused too.
	rel.Alias("9.9.9", "0.3.7")
	if _, err := src.Check(ctx, "0.4.0"); err == nil || !strings.Contains(err.Error(), "does not match latest") {
		t.Fatalf("an old release served as a new one: %v", err)
	}
	rel.SetLatest("0.4.0")
	// A bad signature is refused at the check.
	rel.Put("0.4.0", "SHA256SUMS.sig", fake.Sign(rel.Key, []byte("other")))
	if _, err := src.Check(ctx, "0.3.7"); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("bad signature: %v", err)
	}
}

// GitHub redirects "latest" to the version and every file to another host. mm
// follows that and nothing more.
func TestRedirects(t *testing.T) {
	rel := fake.NewReleases()
	defer rel.Close()
	rel.Publish("0.4.0", "testing", bins)
	src := source(rel, "darwin", "arm64")
	if _, err := src.Check(context.Background(), "0.3.7"); err != nil {
		t.Fatalf("GitHub's own redirects: %v", err)
	}
	plain := 0
	insecure := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { plain++ }))
	defer insecure.Close()
	hops := 0
	mux := http.NewServeMux()
	mux.Handle("/http", http.RedirectHandler(insecure.URL, http.StatusFound))
	mux.Handle("/user", http.RedirectHandler("https://user@127.0.0.1/", http.StatusFound))
	mux.HandleFunc("/loop", func(w http.ResponseWriter, r *http.Request) {
		hops++
		http.Redirect(w, r, "/loop", http.StatusFound)
	})
	mux.HandleFunc("/large", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(make([]byte, 200)) })
	mux.Handle("/to-large", http.RedirectHandler("/large", http.StatusFound))
	ts := httptest.NewTLSServer(mux)
	defer ts.Close()
	src.HTTP = ts.Client()
	for path, want := range map[string]string{"/http": "https only", "/user": "https only", "/loop": "more than 3 redirects", "/to-large": "too large", "/missing": "404"} {
		if _, err := src.get(context.Background(), ts.URL+path, 128); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", path, err, want)
		}
	}
	if _, err := src.get(context.Background(), insecure.URL, 128); err == nil || plain != 0 {
		t.Errorf("a request without https: %v, %d answered", err, plain)
	}
	if hops != maxRedirects+1 {
		t.Errorf("%d requests in a redirect loop", hops)
	}
}
