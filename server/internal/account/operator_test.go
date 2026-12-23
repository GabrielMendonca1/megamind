package account

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What an operator does on the admin page while the server runs: gives a
// person the read-only role and a GitHub login.
func TestOperatorAdminPage(t *testing.T) {
	f := newFixture(t)
	owner := f.signIn(t, founderEmail)
	f.company(t, "acme", owner, nil)
	credential := secret(32)
	token := access(f.authenticate(t, owner, appClient, loopback))
	status(t, f.register(token, "acme", credential), 200)

	if err := f.s.Admin(context.Background(), "nothing", "127.0.0.1:0", nil); err == nil {
		t.Fatal("opened a company that does not exist")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listen := ln.Addr().String()
	ln.Close()
	call := func(method, path, auth, body string) (int, map[string]any) {
		t.Helper()
		r, _ := http.NewRequest(method, "http://"+listen+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", auth)
		w, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Body.Close()
		raw, _ := io.ReadAll(w.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return w.StatusCode, out
	}
	items := func(out map[string]any) []any { list, _ := out["items"].([]any); return list }
	var password string
	session := func(work func()) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ready, done := make(chan struct{}), make(chan error, 1)
		go func() {
			done <- f.s.Admin(ctx, "acme", listen, func(_, _, p string) { password = p; close(ready) })
		}()
		select {
		case <-ready:
		case err := <-done:
			t.Fatal(err)
		}
		work()
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	login := func(password string) (int, string) {
		code, out := call("POST", "/api/collections/_superusers/auth-with-password", "", jsonText(map[string]string{"identity": "operator@megamind.invalid", "password": password}))
		token, _ := out["token"].(string)
		return code, token
	}
	var first, old string
	session(func() {
		first = password
		if code, _ := call("GET", "/_/", "", ""); code != 200 {
			t.Fatalf("admin page: %d", code)
		}
		if _, out := call("GET", "/api/collections/users/records", "", ""); len(items(out)) != 0 {
			t.Fatal("records are readable without signing in")
		}
		code, auth := login(password)
		if code != 200 {
			t.Fatalf("sign-in: %d", code)
		}
		old = auth
		code, out := call("GET", "/api/collections/users/records?filter="+url.QueryEscape(fmt.Sprintf("email=%q", founderEmail)), auth, "")
		if code != 200 || len(items(out)) != 1 {
			t.Fatalf("users: %d %v", code, out)
		}
		path := "/api/collections/users/records/" + items(out)[0].(map[string]any)["id"].(string)
		if code, out := call("PATCH", path, auth, `{"handle":"acme"}`); code != 400 {
			t.Fatalf("a reserved handle was accepted: %d %v", code, out)
		}
		if code, out := call("POST", "/api/backups", auth, `{"name":"before.zip"}`); code != 204 {
			t.Fatalf("backup: %d %v", code, out)
		}
		if _, err := os.Stat(filepath.Join(f.s.companyDir("acme"), "backups", "before.zip")); err != nil {
			t.Fatal(err)
		}
		if code, out := call("PATCH", path, auth, `{"role":"readonly","github_login":"ana-gh"}`); code != 200 || out["github_login"] != "ana-gh" {
			t.Fatalf("update: %d %v", code, out)
		}
	})
	// The running server follows it.
	w := f.api("POST", "/acme/projects", credential, `{"repo_url":"https://github.com/acme/site"}`)
	if w.Code != 403 {
		t.Fatalf("a read-only person added a project: %d %s", w.Code, w.Body)
	}
	session(func() {
		if password == first {
			t.Fatal("the password did not change")
		}
		if code, _ := login(first); code == 200 {
			t.Fatal("an old password still works")
		}
		if _, out := call("GET", "/api/collections/users/records", old, ""); len(items(out)) != 0 {
			t.Fatal("an old session still works")
		}
	})
	// The check in production: a connector token that lives until it is revoked.
	smoke, err := f.s.Smoke("acme", "token", founderEmail)
	if err != nil {
		t.Fatal(err)
	}
	mcp := func() int {
		return f.api("POST", "/acme/mcp", smoke, `{"jsonrpc":"2.0","id":1,"method":"ping"}`).Code
	}
	if mcp() != 200 {
		t.Fatal("the connector token does not work")
	}
	for _, action := range []string{"room", "revoke"} {
		if _, err := f.s.Smoke("acme", action, founderEmail); err != nil {
			t.Fatal(action, err)
		}
	}
	if mcp() != 401 {
		t.Fatal("the connector token outlived its revocation")
	}
	// Never on the server itself.
	for _, path := range []string{"/_/", "/api/acme/_/", "/companies/acme/_/"} {
		status(t, f.request(nil, "GET", path, "", "", ""), 404)
	}
}

func TestRotateKey(t *testing.T) {
	f := newFixture(t)
	owner := f.signIn(t, founderEmail)
	f.company(t, "acme", owner, nil)
	tokens := f.authenticate(t, owner, appClient, loopback)
	idToken := tokens["id_token"].(string)
	sent := f.s.makeInvite("acme", f.accountOf(owner).ID, "friend@example.com", "creator")
	credential := secret(32)
	status(t, f.register(access(tokens), "acme", credential), 200)

	if err := RotateKey(f.s.Data); err != nil {
		t.Fatal(err)
	}
	before := f.s.derive("a purpose")
	f.restart(t)
	if string(before) == string(f.s.derive("a purpose")) {
		t.Fatal("the key did not change")
	}
	if f.accountOf(owner).ID == "" || f.alive("acme", credential) != 200 {
		t.Fatal("the rotation signed somebody out")
	}
	status(t, f.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {appClient}, "refresh_token": {tokens["refresh_token"].(string)}}), 200)
	friend := f.signIn(t, "friend@example.com")
	status(t, f.page(friend, "/invites/"+sent.Code, url.Values{}), 303)
	f.verifyJWT(t, idToken)
	fresh := f.authenticate(t, owner, appClient, loopback)["id_token"].(string)
	f.verifyJWT(t, fresh)
	keys := func() int {
		return len(parse[struct{ Keys []any }](t, f.request(nil, "GET", "/.well-known/jwks.json", "", "", "")).Keys)
	}
	if keys() != 2 {
		t.Fatalf("%d keys published", keys())
	}
	f.clock.Add(int64(retiredKeyAge.Seconds()) + 60)
	if keys() != 1 {
		t.Fatal("the retired key is still published")
	}
	f.verifyJWT(t, fresh)
}
