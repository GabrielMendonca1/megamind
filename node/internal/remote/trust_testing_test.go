//go:build testing

package remote

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// The testing build trusts MEGAMIND_TEST_CA; it is read in init, so the
// check runs in a child test process.
func TestTestingBuildTrustsTestCA(t *testing.T) {
	if os.Getenv("MM_TRUST_CHILD_URL") != "" {
		resp, err := NewHTTPClient().Get(os.Getenv("MM_TRUST_CHILD_URL"))
		if err != nil {
			t.Fatalf("test CA not trusted: %v", err)
		}
		resp.Body.Close()
		return
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestTestingBuildTrustsTestCA$")
	cmd.Env = append(os.Environ(), TestCAEnv+"="+ca, "MM_TRUST_CHILD_URL="+srv.URL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
}
