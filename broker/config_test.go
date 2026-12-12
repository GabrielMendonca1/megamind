package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMetadataIgnoresHost(t *testing.T) {
	t.Setenv("BROKER_PUBLIC_URL", "https://broker.example")
	t.Setenv("BROKER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("BROKER_DB", t.TempDir()+"/broker.sqlite")
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newBroker(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.db.Close() })
	for path, expected := range map[string]map[string]string{
		"/.well-known/oauth-authorization-server":   {"issuer": "https://broker.example", "token_endpoint": "https://broker.example/oauth/token"},
		"/.well-known/oauth-protected-resource/mcp": {"resource": "https://broker.example/mcp"},
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "other.example"
		rec := httptest.NewRecorder()
		b.handler().ServeHTTP(rec, req)
		var data map[string]any
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &data) != nil {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		for k, v := range expected {
			if data[k] != v {
				t.Fatalf("%s: %s = %v, want %s", path, k, data[k], v)
			}
		}
	}
}

func TestMountedDiscovery(t *testing.T) {
	const root = "https://mainframe.ogtecnologia.com.br"
	const public = root + "/megamind"
	t.Setenv("BROKER_PUBLIC_URL", public)
	t.Setenv("BROKER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("BROKER_DB", t.TempDir()+"/broker.sqlite")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newBroker(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.db.Close()
	h := b.handler()
	request := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		req.Host = "untrusted.example"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, path := range []string{"/.well-known/oauth-authorization-server/megamind", "/.well-known/openid-configuration/megamind", "/megamind/.well-known/oauth-authorization-server", "/.well-known/oauth-authorization-server", "/.well-known/openid-configuration"} {
		res := request(path)
		if res.Code != 200 {
			t.Fatalf("%s: %d", path, res.Code)
		}
		data := jsonAs[map[string]any](t, res.Body.Bytes())
		for field, value := range map[string]string{"issuer": public, "authorization_endpoint": public + "/oauth/authorize", "token_endpoint": public + "/oauth/token", "registration_endpoint": public + "/oauth/register"} {
			if data[field] != value {
				t.Fatalf("%s %s: got %v, want %q", path, field, data[field], value)
			}
		}
	}
	for _, path := range []string{"/.well-known/oauth-protected-resource/megamind/mcp", "/.well-known/oauth-protected-resource/mcp"} {
		res := request(path)
		if res.Code != 200 {
			t.Fatalf("%s: %d", path, res.Code)
		}
		data := jsonAs[struct {
			Resource string
			AS       []string `json:"authorization_servers"`
		}](t, res.Body.Bytes())
		if data.Resource != public+"/mcp" || len(data.AS) != 1 || data.AS[0] != public {
			t.Fatalf("metadata: %+v", data)
		}
	}
	res := request("/mcp")
	if res.Code != 401 || res.Header().Get("WWW-Authenticate") != `Bearer resource_metadata="`+root+`/.well-known/oauth-protected-resource/megamind/mcp"` {
		t.Fatalf("MCP challenge: %d %s", res.Code, res.Header().Get("WWW-Authenticate"))
	}
	if res := request("/healthz"); res.Code != 200 {
		t.Fatalf("health: %d", res.Code)
	}
	if res := request("/.well-known/oauth-protected-resource/api/omni/mcp"); res.Code != 404 {
		t.Fatalf("hub metadata captured: %d", res.Code)
	}
	for _, bad := range []string{"http://localhost/megamind", public + "?", public + "?q=x", public + "#", public + "/../api/omni", root + "/mega%2fmind"} {
		t.Setenv("BROKER_PUBLIC_URL", bad)
		if _, err := loadConfig(); err == nil {
			t.Fatalf("BROKER_PUBLIC_URL inválido aceito: %s", bad)
		}
	}
}
