package update

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"megamind/node/internal/fake"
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
	for goos, want := range map[string]string{"darwin/arm64": "mm-darwin-arm64", "darwin/amd64": "mm-darwin-amd64", "windows/amd64": "mm-windows-amd64.exe", "windows/arm64": "mm-windows-arm64.exe", "linux/amd64": "", "windows/386": ""} {
		os, arch, _ := strings.Cut(goos, "/")
		if got := Asset(os, arch); got != want {
			t.Errorf("Asset(%s) = %q, want %q", goos, got, want)
		}
	}
}

// The key compiled into mm is the one the installers pin.
func TestReleaseKeyIsTheInstallerPin(t *testing.T) {
	pin, err := os.ReadFile(filepath.Join("..", "..", "install", "mm-release.pub.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pin, releaseKeyPEM) {
		t.Fatal("internal/update/mm-release.pub.pem differs from node/install/mm-release.pub.pem; run node/install/embed-key.sh")
	}
	if ReleaseKey().N.BitLen() != 3072 {
		t.Fatal("not RSA-3072")
	}
}

var bins = map[string][]byte{"mm-darwin-arm64": []byte("mac"), "mm-windows-amd64.exe": []byte("win")}

func signed(t *testing.T, version, channel string) (Manifest, *rsa.PrivateKey, []byte, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		t.Fatal(err)
	}
	sums := fake.Sums(version, channel, bins)
	sig := fake.Sign(key, sums)
	m, err := Verify(sums, sig, &key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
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
	base := "https://site.test"
	r, err := m.Offer(base, "0.4.0", "production", "0.3.7", "mm-darwin-arm64")
	if err != nil || r.URL != base+"/mm/0.4.0/mm-darwin-arm64" || r.SHA256 != m.Files["mm-darwin-arm64"] {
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
		if _, err := m.Offer(base, c.named, c.channel, c.current, c.asset); err == nil {
			t.Errorf("%s: offered", name)
		}
	}
}

func source(rel *fake.Releases, goos, goarch string) Source {
	key := rel.Key.PublicKey
	return Source{Base: rel.URL, Key: &key, Channel: "testing", HTTP: http.DefaultClient, GOOS: goos, GOARCH: goarch}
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
	if _, err := source(rel, "linux", "amd64").Check(ctx, "0.3.7"); err == nil || !strings.Contains(err.Error(), "platform") {
		t.Fatalf("linux has no release binary: %v", err)
	}
	prod := src
	prod.Channel = "production"
	if _, err := prod.Check(ctx, "0.3.7"); err == nil || !strings.Contains(err.Error(), "channel") {
		t.Fatalf("a production build took a testing release: %v", err)
	}
	dir := t.TempDir()
	path, err := src.Download(ctx, r, dir)
	if err != nil {
		t.Fatal(err)
	}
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
	// A bad signature is refused at the check.
	rel.Put("0.4.0", "SHA256SUMS.sig", fake.Sign(rel.Key, []byte("other")))
	if _, err := src.Check(ctx, "0.3.7"); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("bad signature: %v", err)
	}
}

func TestDownloadRefusesRedirect(t *testing.T) {
	rel := fake.NewReleases()
	defer rel.Close()
	src := source(rel, "darwin", "arm64")
	_, err := src.Download(context.Background(), Release{Version: "0.4.0", Asset: "mm-darwin-arm64", URL: rel.URL + "/elsewhere"}, t.TempDir())
	if err == nil {
		t.Fatal("downloaded a missing file")
	}
	redirect := Source{Base: rel.URL, HTTP: &http.Client{}}
	mux := http.NewServeMux()
	mux.Handle("/", http.RedirectHandler(rel.URL+"/mm/latest", http.StatusFound))
	ts := newServer(mux)
	defer ts.Close()
	redirect.Base = ts.URL
	if _, err := redirect.get(context.Background(), ts.URL+"/mm/latest", 128); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("followed a redirect: %v", err)
	}
}
