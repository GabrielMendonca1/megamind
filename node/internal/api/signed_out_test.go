package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"megamind/node/internal/engine"
)

// bearerLog records the bearer of every outgoing request while armed.
type bearerLog struct {
	base    http.RoundTripper
	mu      sync.Mutex
	armed   bool
	bearers []string
}

func (l *bearerLog) RoundTrip(r *http.Request) (*http.Response, error) {
	l.mu.Lock()
	if l.armed {
		l.bearers = append(l.bearers, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	}
	l.mu.Unlock()
	return l.base.RoundTrip(r)
}

func (l *bearerLog) arm() {
	l.mu.Lock()
	l.armed, l.bearers = true, nil
	l.mu.Unlock()
}

// After the site session ends, MCP tools of an open session send nothing to
// the hub with the device bearer.
func TestMCPToolsAfterSiteSignOutReachNoHub(t *testing.T) {
	log := &bearerLog{}
	c, _, hub, _ := startWithOptions(t, nil, func(opt *engine.Options) {
		client := *opt.HTTP
		log.base = client.Transport
		client.Transport = log
		opt.HTTP = &client
	})
	cwd := t.TempDir()
	signInMappedSession(t, c, cwd)
	openSession(t, c, sessionA, cwd, "pi", os.Getpid())
	deviceRequests := func() int {
		log.mu.Lock()
		bearers := append([]string(nil), log.bearers...)
		log.mu.Unlock()
		n := 0
		hub.Lock(func() {
			for _, b := range bearers {
				sum := sha256.Sum256([]byte(b))
				if hub.Devices[hex.EncodeToString(sum[:])] != nil {
					n++
				}
			}
		})
		return n
	}
	tools := func() {
		for _, call := range []struct {
			name string
			args map[string]any
		}{
			{"context_delta", map[string]any{"session_id": sessionA}},
			{"onboard_plan", map[string]any{}},
			{"who", map[string]any{"session_id": sessionA}},
		} {
			var res struct{}
			sessionCall(t, c, "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": call.name, "arguments": call.args}}, &res)
		}
	}
	log.arm()
	tools()
	if deviceRequests() == 0 {
		t.Fatal("fixture: the MCP tools reached no hub while signed in")
	}

	var status struct {
		SignedIn bool `json:"signed_in"`
	}
	sessionCall(t, c, "GET", "/v1/status", nil, &status)
	if !status.SignedIn {
		t.Fatal("fixture: not signed in")
	}
	hub.Lock(func() { hub.CompaniesStatus = http.StatusUnauthorized })
	_ = c.Do(context.Background(), "POST", "/v1/sync", nil, nil)
	sessionCall(t, c, "GET", "/v1/status", nil, &status)
	if status.SignedIn {
		t.Fatal("fixture: the site session did not end")
	}
	log.arm()
	tools()
	if n := deviceRequests(); n != 0 {
		t.Fatalf("%d hub requests with the device bearer after site sign-out", n)
	}
}
