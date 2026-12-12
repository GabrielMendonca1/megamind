//go:build testing

package remote

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
)

// TestCAEnv names a PEM file of extra roots trusted for HTTPS, so a contract
// test can sign in against a local HTTPS site. Only builds with the
// `testing` tag read it; node/build.sh release builds do not contain this
// file.
const TestCAEnv = "MEGAMIND_TEST_CA"

func init() {
	path := os.Getenv(TestCAEnv)
	if path == "" {
		return
	}
	pem, err := os.ReadFile(path)
	if err != nil {
		panic(fmt.Sprintf("%s: %v", TestCAEnv, err))
	}
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if !roots.AppendCertsFromPEM(pem) {
		panic(TestCAEnv + ": no PEM certificate")
	}
	fmt.Fprintf(os.Stderr, "mm: test build, trusting the extra roots in %s\n", path)
	testTransport = func() http.RoundTripper {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
		return t
	}
}
