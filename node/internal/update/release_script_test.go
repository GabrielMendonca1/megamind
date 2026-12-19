package update

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// What node/release.sh produces is what mm's updater accepts. CI runs it
// (MM_TEST_RELEASE_SCRIPT=1, it builds four binaries); with
// MM_VERIFY_RELEASE_DIR and MM_VERIFY_RELEASE_KEY it checks a real release
// directory against its public key instead (the release job of mm.yml).
func TestReleaseScriptOutputVerifies(t *testing.T) {
	dir, keyPath := os.Getenv("MM_VERIFY_RELEASE_DIR"), os.Getenv("MM_VERIFY_RELEASE_KEY")
	var key *rsa.PublicKey
	channel := "production"
	switch {
	case dir != "":
		raw, err := os.ReadFile(keyPath)
		if err != nil {
			t.Fatal(err)
		}
		if key, err = ParseKey(raw); err != nil {
			t.Fatal(err)
		}
	case os.Getenv("MM_TEST_RELEASE_SCRIPT") == "1":
		priv, err := rsa.GenerateKey(rand.Reader, 3072)
		if err != nil {
			t.Fatal(err)
		}
		work := t.TempDir()
		keyFile := filepath.Join(work, "testing.key")
		der, _ := x509.MarshalPKCS8PrivateKey(priv)
		if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "release.sh", "9.9.9")
		cmd.Dir = filepath.Join("..", "..")
		cmd.Env = append(os.Environ(), "MM_TAGS=testing", "MM_SIGNING_KEY="+keyFile, "MM_RELEASES_OUT="+work)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("release.sh: %v\n%s", err, out)
		}
		dir, key, channel = filepath.Join(work, "9.9.9"), &priv.PublicKey, "testing"
	default:
		t.Skip("set MM_TEST_RELEASE_SCRIPT=1 (builds a release) or MM_VERIFY_RELEASE_DIR")
	}
	sums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	sig, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS.sig"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := Verify(sums, sig, key)
	if err != nil {
		t.Fatal(err)
	}
	if m.Channel != channel || filepath.Base(dir) != m.Version {
		t.Fatalf("manifest %s %s in %s", m.Version, m.Channel, dir)
	}
	for _, target := range [][2]string{{"darwin", "arm64"}, {"darwin", "amd64"}, {"windows", "amd64"}, {"windows", "arm64"}} {
		r, err := m.Offer("https://site.test", m.Version, channel, "0.0.1", Asset(target[0], target[1]))
		if err != nil {
			t.Fatalf("%v: %v", target, err)
		}
		if got, err := FileSHA256(filepath.Join(dir, r.Asset)); err != nil || got != r.SHA256 {
			t.Fatalf("%s: %v", r.Asset, err)
		}
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		if err := Preflight(context.Background(), filepath.Join(dir, "mm-darwin-arm64"), m.Version); err != nil {
			t.Fatal(err)
		}
	}
}
