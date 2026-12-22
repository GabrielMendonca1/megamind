// Added to the real binaries by a build-only overlay (run.py go_build): the
// fixture's TLS root, and its DNS. Every name a process looks up goes to the
// fixture, which writes it down and answers that it does not exist.
package main

import (
	"context"
	"crypto/x509"
	"net"
	"os"
)

func init() {
	if path := os.Getenv("MM_E2E_CA"); path != "" {
		pem, err := os.ReadFile(path)
		if err != nil {
			panic(err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			panic("missing fixture CA")
		}
		x509.SetFallbackRoots(roots)
	}
	if dns := os.Getenv("MM_E2E_DNS"); dns != "" {
		net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "udp", dns)
		}}
	}
}
