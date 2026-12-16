//go:build testing

// mm-smoke-fixture is a loopback-only fake directory for installer CI.
package main

import (
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync/atomic"

	"megamind/node/internal/fake"
)

func main() {
	if len(os.Args) != 4 {
		log.Fatal("usage: mm-smoke-fixture release-dir ca-file endpoint-file")
	}
	const account = "acc_aaaaaaaaaaaaaaaaaaaa"
	site := fake.New()
	defer site.Close()
	site.Lock(func() {
		site.Names["fixture"] = "Fixture"
		site.Members[account] = []string{"fixture"}
		site.Projects["fixture"] = []map[string]any{{"id": "smoke", "title": "Smoke", "repos": []string{"github.com/example/smoke"}}}
		site.RevokeFamilyOnReuse = os.Getenv("FIXTURE_REVOKE_FAMILY") == "1"
	})
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(os.Args[2], pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: site.Certificate().Raw}), 0600); err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	// Both the redirect body and the target are executable fixtures, so the
	// smoke detects either being emitted into Invoke-Expression.
	const redirectScript = `throw 'MM_REDIRECT_SCRIPT_EXECUTED'`
	var redirectRequests, targetRequests atomic.Int32
	mux.HandleFunc("GET /bootstrap-ok", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, `'MM_BOOTSTRAP_EXECUTED'`)
	})
	mux.HandleFunc("GET /bootstrap-redirect", func(w http.ResponseWriter, r *http.Request) {
		redirectRequests.Add(1)
		w.Header().Set("Location", "/bootstrap-target")
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusFound)
		_, _ = io.WriteString(w, redirectScript)
	})
	mux.HandleFunc("GET /bootstrap-target", func(w http.ResponseWriter, r *http.Request) {
		targetRequests.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, redirectScript)
	})
	mux.HandleFunc("GET /bootstrap-counts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, strconv.Itoa(int(redirectRequests.Load()))+","+strconv.Itoa(int(targetRequests.Load())))
	})
	mux.Handle("GET /mm/", http.StripPrefix("/mm/", http.FileServer(http.Dir(os.Args[1]))))
	mux.HandleFunc("POST /authorize", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<10))
		if err != nil {
			http.Error(w, "invalid fixture URL", 400)
			return
		}
		// Only the fake issuer is reachable through this test route.
		if !sameAuthorizeOrigin(string(raw), site.URL) {
			http.Error(w, "invalid fixture URL", 400)
			return
		}
		if err := site.Authorize(account, string(raw)); err != nil {
			http.Error(w, "fixture login failed", 400)
			return
		}
		w.WriteHeader(204)
	})
	info, _ := json.Marshal(map[string]string{"base": "http://" + l.Addr().String(), "site": site.URL})
	if err := os.WriteFile(os.Args[3], info, 0600); err != nil {
		log.Fatal(err)
	}
	if err := http.Serve(l, mux); err != nil {
		log.Fatal(err)
	}
}

func sameAuthorizeOrigin(raw, origin string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.User == nil && u.Scheme+"://"+u.Host == origin && u.Path == "/authorize"
}
