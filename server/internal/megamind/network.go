package megamind

import (
	"net"
	"net/http"
	"os"
	"strings"
)

// Who is calling. A TLS-terminating proxy must be named in
// MEGAMIND_TRUSTED_PROXY_CIDRS (comma-separated); forwarding headers of any
// other peer are ignored. MEGAMIND_ALLOW_LOCAL_HTTP=true is only for tests on
// loopback.

func peer(r *http.Request) (string, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil {
		for s := range strings.SplitSeq(os.Getenv("MEGAMIND_TRUSTED_PROXY_CIDRS"), ",") {
			_, network, err := net.ParseCIDR(strings.TrimSpace(s))
			if err == nil && network.Contains(ip) {
				return host, true
			}
		}
	}
	return host, false
}

// ClientIP is the address of the person's computer.
func ClientIP(r *http.Request) string {
	host, trusted := peer(r)
	if trusted { // Nearest forwarded address only; proxies must overwrite or append this header.
		chain := r.Header.Get("X-Forwarded-For")
		last := chain[strings.LastIndexByte(chain, ',')+1:]
		if ip := net.ParseIP(strings.TrimSpace(last)); ip != nil {
			return ip.String()
		}
	}
	return host
}

// Secure reports whether the request came over TLS.
func Secure(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	host, trusted := peer(r)
	if trusted && r.Header.Get("X-Forwarded-Proto") == "https" {
		return true
	}
	ip := net.ParseIP(host)
	return os.Getenv("MEGAMIND_ALLOW_LOCAL_HTTP") == "true" && ip != nil && ip.IsLoopback()
}
