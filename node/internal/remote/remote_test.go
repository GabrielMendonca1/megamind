package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewOIDCRequiresBareHTTPSOrigin(t *testing.T) {
	for _, bad := range []string{"http://site.example", "https://site.example/", "https://u:p@site.example", "https://site.example/path", "https://site.example?x=1", "https://site.example#f"} {
		if _, err := NewOIDC(bad, http.DefaultClient); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if _, err := NewOIDC("https://site.example:8443", http.DefaultClient); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyIDToken(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kid": "k1", "kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "x": base64.RawURLEncoding.EncodeToString(pub)}}})
	}))
	defer srv.Close()
	o, err := NewOIDC(srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	sign := func(k ed25519.PrivateKey, kid string, claims map[string]any) string {
		head, _ := json.Marshal(map[string]string{"alg": "EdDSA", "kid": kid})
		body, _ := json.Marshal(claims)
		msg := base64.RawURLEncoding.EncodeToString(head) + "." + base64.RawURLEncoding.EncodeToString(body)
		return msg + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(k, []byte(msg)))
	}
	exp := time.Now().Add(time.Minute).Unix()
	good := map[string]any{"iss": srv.URL, "sub": "acc_abcdefghijklmnopqrst", "aud": ClientID, "azp": ClientID, "exp": exp, "nonce": "n"}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for a, b := range good {
			m[a] = b
		}
		m[k] = v
		return m
	}
	ctx := context.Background()
	if sub, err := o.verifyIDToken(ctx, srv.URL, sign(key, "k1", good), "n"); err != nil || sub != "acc_abcdefghijklmnopqrst" {
		t.Fatalf("good token: %q %v", sub, err)
	}
	cases := map[string]string{
		"other key":   sign(other, "k1", good),
		"unknown kid": sign(key, "k2", good),
		"nonce":       sign(key, "k1", with("nonce", "x")),
		"issuer":      sign(key, "k1", with("iss", "https://evil.example")),
		"audience":    sign(key, "k1", with("aud", "hub-lumen")),
		"azp":         sign(key, "k1", with("azp", "hub-lumen")),
		"multi-aud":   sign(key, "k1", map[string]any{"iss": srv.URL, "sub": "acc_abcdefghijklmnopqrst", "aud": []string{ClientID, "x"}, "exp": exp, "nonce": "n"}),
		"expired":     sign(key, "k1", with("exp", time.Now().Add(-time.Minute).Unix())),
		"subject":     sign(key, "k1", with("sub", "someone")),
		"malformed":   "a.b",
	}
	for name, tok := range cases {
		if _, err := o.verifyIDToken(ctx, srv.URL, tok, "n"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCompanyValidate(t *testing.T) {
	good := Company{Slug: "lumen", Name: "Lumen", MCPURL: "https://hub.example/api/lumen/mcp", EventsURL: "https://hub.example/api/lumen/events", APIPrefix: "/api/lumen", Role: "owner", State: "active"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	if good.API() != "https://hub.example/api/lumen" {
		t.Fatal(good.API())
	}
	bad := []func(c *Company){
		func(c *Company) { c.Slug = "api" },
		func(c *Company) { c.MCPURL = "http://hub.example/api/lumen/mcp" },
		func(c *Company) { c.EventsURL = "https://other.example/api/lumen/events" },
		func(c *Company) { c.APIPrefix = "/api/../x" },
		func(c *Company) { c.APIPrefix = "api/lumen" },
		func(c *Company) { c.State = "deleting" },
		func(c *Company) { c.Name = " " },
	}
	for i, change := range bad {
		c := good
		change(&c)
		if c.Validate() == nil {
			t.Errorf("case %d accepted: %+v", i, c)
		}
	}
}

func TestEventsParsesFramesAndRefusal(t *testing.T) {
	deny := false
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deny {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(403)
			fmt.Fprint(w, `{"error":"forbidden"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": connected\n\nevent: command\ndata: {\"kind\":\"command\"}\n\n: keepalive\n\nevent: chat\ndata: a\ndata: b\n\n")
	}))
	defer srv.Close()
	c := Company{MCPURL: srv.URL + "/api/x/mcp", EventsURL: srv.URL + "/api/x/events", APIPrefix: "/api/x"}
	h := &Hub{HTTP: srv.Client()}
	var got []string
	connected := false
	err := h.Events(context.Background(), c, "b", func() { connected = true }, func(e Event) { got = append(got, e.Kind+"="+e.Data) })
	if !connected || strings.Join(got, "|") != `command={"kind":"command"}|chat=a`+"\n"+`b` {
		t.Fatalf("connected=%v got %q err %v", connected, got, err)
	}
	deny = true
	err = h.Events(context.Background(), c, "b", func() {}, func(Event) {})
	if !Denied(err) {
		t.Fatalf("refusal: %v", err)
	}
}

func TestCredentialHashIsHexOfASCIIBearer(t *testing.T) {
	bearer, hash := NewBearer()
	if len(bearer) != 43 || strings.ContainsAny(bearer, "+/=") || hash != CredentialHash(bearer) || len(hash) != 64 {
		t.Fatalf("%q %q", bearer, hash)
	}
	if CredentialHash("abc") != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatal("hash rule")
	}
}

func TestCompanyDirectoryState(t *testing.T) {
	for in, want := range map[string]string{"": "", "ready": "ready", "pending": "pending", "link_required": "link_required", "failed": "failed", "suspended": "", "READY": ""} {
		if got := (Company{SyncState: in}).DirectoryState(); got != want {
			t.Errorf("DirectoryState(%q) = %q, want %q", in, got, want)
		}
	}
	c := Company{Slug: "acme", Name: "Acme", MCPURL: "https://hub.example/api/acme/mcp", EventsURL: "https://hub.example/api/acme/events", APIPrefix: "/api/acme", Role: "creator", State: "active", SyncState: "something_new"}
	if err := c.Validate(); err != nil {
		t.Fatalf("an unknown sync_state must not invalidate the row: %v", err)
	}
}
