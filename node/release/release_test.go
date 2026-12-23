package release

import (
	"bytes"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The installers, and the copies the server and the website embed, carry this
// origin and this key: apply.sh was run after the last change.
func TestInstallersCarryTheOriginAndKey(t *testing.T) {
	if !regexp.MustCompile(`^https://[a-z0-9.-]+(/[A-Za-z0-9._-]+)+$`).MatchString(Origin()) {
		t.Fatalf("origin %q", Origin())
	}
	block, _ := pem.Decode(Key)
	if block == nil {
		t.Fatal("key.pub.pem is not PEM")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	lf := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) }
	for name, key := range map[string]string{
		"install.sh":  string(lf(Key)),
		"install.ps1": fmt.Sprintf("'%X'", pub.(*rsa.PublicKey).N),
	} {
		installer, err := os.ReadFile(filepath.Join("..", "install", name))
		if err != nil {
			t.Fatal(err)
		}
		installer = lf(installer)
		if !strings.Contains(string(installer), "'"+Origin()+"' # MM_RELEASES") || !strings.Contains(string(installer), key) {
			t.Errorf("%s has another origin or key; run node/release/apply.sh", name)
		}
		for _, dir := range []string{"server/internal/account", "website"} {
			copied, err := os.ReadFile(filepath.Join("..", "..", dir, "mm-install", name))
			if err != nil || !bytes.Equal(lf(copied), installer) {
				t.Errorf("%s/mm-install/%s differs; run node/release/apply.sh (%v)", dir, name, err)
			}
		}
	}
}
