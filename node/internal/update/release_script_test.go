package update

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// What node/release.sh produces is what mm's updater accepts. CI runs it
// (MM_TEST_RELEASE_SCRIPT=1, it builds every binary); with
// MM_VERIFY_RELEASE_DIR it checks a real release directory under the key in
// node/release instead (release.yml).
func TestReleaseScriptOutputVerifies(t *testing.T) {
	dir := os.Getenv("MM_VERIFY_RELEASE_DIR")
	var key *rsa.PublicKey
	channel := "production"
	switch {
	case dir != "":
		key = ReleaseKey()
	case os.Getenv("MM_TEST_RELEASE_SCRIPT") == "1":
		priv, err := rsa.GenerateKey(rand.Reader, 3072)
		must(t, err)
		work := t.TempDir()
		keyFile := filepath.Join(work, "testing.key")
		der, _ := x509.MarshalPKCS8PrivateKey(priv)
		must(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600))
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
	must(t, err)
	sig, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS.sig"))
	must(t, err)
	m, err := Verify(sums, sig, key)
	must(t, err)
	if latest, err := os.ReadFile(filepath.Join(dir, "latest")); err != nil || string(latest) != m.Version+"\n" {
		t.Fatalf("latest: %q %v", latest, err)
	}
	if m.Channel != channel || filepath.Base(dir) != m.Version {
		t.Fatalf("manifest %s %s in %s", m.Version, m.Channel, dir)
	}
	for _, target := range [][2]string{{"darwin", "arm64"}, {"darwin", "amd64"}, {"linux", "arm64"}, {"linux", "amd64"}, {"windows", "amd64"}, {"windows", "arm64"}} {
		r, err := m.Offer(m.Version, channel, "0.0.1", Asset(target[0], target[1]))
		if err != nil {
			t.Fatalf("%v: %v", target, err)
		}
		if raw, err := os.ReadFile(filepath.Join(dir, r.Asset)); err != nil || fmt.Sprintf("%x", sha256.Sum256(raw)) != r.SHA256 {
			t.Fatalf("%s: %v", r.Asset, err)
		}
	}
	if runtime.GOOS != "windows" {
		must(t, Preflight(context.Background(), filepath.Join(dir, Asset(runtime.GOOS, runtime.GOARCH)), m.Version))
	}
}
