package channels

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/paths"
	"megamind/node/internal/vault"
)

// A desktop login, token service and mailbox, with no route to Google.
// Only the browser's reply to the loopback listener uses a real connection.
type fakeGoogle struct {
	t                                     *testing.T
	client                                Client
	file, dir                             string
	state, redirect, challenge            string
	wrongState                            bool
	callbackScope                         string
	scope, access, refresh                string
	lifetime                              int
	exchanges, renewals, gets             int
	revoked, redirectToken, retry, rotate bool
	get                                   func(http.ResponseWriter, *http.Request)
}

func newGoogle(t *testing.T) *fakeGoogle {
	t.Helper()
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "PATH"} {
		t.Setenv(key, home)
	}
	t.Setenv("MEGAMIND_VAULT", "file")
	layout := paths.New(filepath.Join(home, "mm home"))
	t.Setenv("MEGAMIND_HOME", layout.Root)
	f := &fakeGoogle{t: t, file: filepath.Join(home, "desktop.json"), scope: gmailScope, lifetime: 3600,
		dir: filepath.Join(layout.State, "channels", testAccount, "gmail")}
	f.client = Client{Layout: layout, Account: testAccount, Browser: f.browser, google: f,
		Projects: []Project{{Server: "https://shop.invalid", Person: "jo", Company: "shop", Key: "orders"}}}
	const contents = `{"installed":{"client_id":"desktop.apps.googleusercontent.com","client_secret":"test-client-secret","auth_uri":"https://bad.invalid/auth","token_uri":"https://bad.invalid/token"}}`
	if err := os.WriteFile(f.file, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fakeGoogle) browser(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || !strings.HasPrefix(raw, "https://accounts.google.com/o/oauth2/v2/auth?") || strings.Contains(raw, "test-client-secret") {
		f.t.Fatal("wrong authorization URL")
	}
	q := u.Query()
	if q.Get("response_type") != "code" || q.Get("client_id") != "desktop.apps.googleusercontent.com" ||
		q.Get("access_type") != "offline" || q.Get("prompt") != "consent" || len(q["scope"]) != 1 ||
		q.Get("scope") != "https://www.googleapis.com/auth/gmail.readonly" || q.Get("include_granted_scopes") == "true" ||
		q.Get("code_challenge_method") != "S256" || q.Has("code_verifier") || len(q.Get("code_challenge")) != 43 ||
		len(q.Get("state")) < 32 || q.Get("state") == f.state || q.Get("code_challenge") == f.challenge {
		f.t.Fatal("wrong scope, state or PKCE request")
	}
	f.state, f.redirect, f.challenge = q.Get("state"), q.Get("redirect_uri"), q.Get("code_challenge")
	back, err := url.Parse(f.redirect)
	if err != nil || back.Scheme != "http" || back.Hostname() != "127.0.0.1" || back.Port() == "" || back.Path != "/callback" {
		f.t.Fatal("not a loopback callback")
	}
	answer := url.Values{"state": {f.state}, "code": {"a/private+code"}}
	if f.wrongState {
		answer.Set("state", "not-this-browser")
	}
	if f.callbackScope != "" {
		answer.Set("scope", f.callbackScope)
	}
	back.RawQuery = answer.Encode()
	c := http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	r, err := c.Get(back.String())
	if err != nil {
		f.t.Fatal(err)
	}
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, 2048))
	want := http.StatusOK
	if f.wrongState || f.callbackScope != "" && f.callbackScope != gmailScope {
		want = http.StatusBadRequest
	}
	if err != nil || r.StatusCode != want || strings.Contains(string(body), "private") || strings.Contains(string(body), f.state) {
		f.t.Fatal("callback status or content", r.StatusCode, err)
	}
	return nil
}

func (f *fakeGoogle) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	u := r.URL.String()
	switch {
	case r.Method == http.MethodPost && u == "https://oauth2.googleapis.com/token":
		defer r.Body.Close()
		f.tokens(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(u, "https://gmail.googleapis.com/gmail/v1/users/me/"):
		if f.access == "" || r.Header.Get("Authorization") != "Bearer "+f.access {
			f.t.Fatal("access token absent or stale")
		}
		f.gets++
		switch {
		case f.retry:
			f.retry = false
			http.Error(w, private, http.StatusUnauthorized)
		case f.get != nil:
			f.get(w, r)
		case r.URL.Path == "/gmail/v1/users/me/labels":
			fmt.Fprint(w, `{"labels":[{"id":"Label_123","name":"Invoices"},{"id":"INBOX","name":"INBOX"}]}`)
		default:
			f.t.Fatal("asked for mail before reading a label")
		}
	default:
		f.t.Fatal("unexpected destination, method or redirect", r.Method, r.URL.Host)
	}
	return w.Result(), nil
}

func (f *fakeGoogle) tokens(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		f.t.Fatal(err)
	}
	p := r.PostForm
	if p.Get("client_id") != "desktop.apps.googleusercontent.com" || p.Get("client_secret") != "test-client-secret" || p.Has("scope") {
		f.t.Fatal("wrong app or a second scope request")
	}
	refresh := ""
	switch p.Get("grant_type") {
	case "authorization_code":
		f.exchanges++
		v := p.Get("code_verifier")
		hash := sha256.Sum256([]byte(v))
		if len(v) < 43 || len(v) > 128 || v == f.state || base64.RawURLEncoding.EncodeToString(hash[:]) != f.challenge ||
			p.Get("code") != "a/private+code" || p.Get("redirect_uri") != f.redirect {
			f.t.Fatal("wrong code, redirect or verifier")
		}
		if f.redirectToken {
			w.Header().Set("Location", "https://bad.invalid/token")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		refresh = "test-refresh-1"
	case "refresh_token":
		f.renewals++
		if f.refresh == "" || p.Get("refresh_token") != f.refresh || p.Has("code") {
			f.t.Fatal("wrong refresh token")
		}
		if f.revoked {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error":"invalid_grant","error_description":%q}`, private)
			return
		}
		if f.rotate {
			refresh = "test-refresh-2"
		}
	default:
		f.t.Fatal("unexpected grant")
	}
	f.access = fmt.Sprint("test-access-", f.exchanges+f.renewals)
	token := map[string]any{"access_token": f.access, "token_type": "Bearer", "expires_in": f.lifetime, "scope": f.scope}
	if refresh != "" {
		f.refresh = refresh
		token["refresh_token"] = refresh
	}
	_ = json.NewEncoder(w).Encode(token)
}

func (f *fakeGoogle) connect() error {
	var out bytes.Buffer
	err := f.client.Command(f.t.Context(), []string{"connect", "gmail", "--client", f.file}, &out)
	text := out.String() + fmt.Sprint(err)
	for _, secret := range []string{private, "test-client-secret", "private+code", "test-access", "test-refresh"} {
		if strings.Contains(text, secret) {
			f.t.Fatal("secret in sign-in output")
		}
	}
	return err
}

func (f *fakeGoogle) stored() (string, error) {
	return vault.NewFile(paths.New(f.dir).VaultFile()).Get(gmailKey)
}

func TestGmailLogin(t *testing.T) {
	f := newGoogle(t)
	if err := f.connect(); err != nil || f.exchanges != 1 || f.gets != 0 {
		t.Fatal(err, f.exchanges, f.gets)
	}
	if got := command(t, f.client); !strings.Contains(got, "Gmail: connected") || strings.Contains(got, "Invoices") {
		t.Fatal(got)
	}
	command(t, f.client, "allow", "gmail", "Invoices", "--project", "orders")
	if got := command(t, f.client); !strings.Contains(got, `shop/orders: "Invoices" (Label_123)`) || strings.Contains(got, "INBOX") {
		t.Fatal(got)
	}
	value, err := f.stored()
	if err != nil || !strings.Contains(value, f.refresh) || !strings.Contains(value, f.access) || !strings.Contains(value, "test-client-secret") {
		t.Fatal("tokens not in vault", err)
	}
	err = filepath.WalkDir(f.client.Layout.Root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || path == paths.New(f.dir).VaultFile() {
			return err
		}
		raw, err := os.ReadFile(path)
		for _, secret := range []string{f.refresh, f.access, "test-client-secret", f.state, "private+code"} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Errorf("secret in %s", path)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	command(t, f.client, "deny", "gmail", "Label_123")
	if got := command(t, f.client); strings.Contains(got, "Invoices") {
		t.Fatal(got)
	}
	command(t, f.client, "allow", "gmail", "INBOX", "--project", "orders")
	if err := f.connect(); err != nil {
		t.Fatal(err)
	}
	if got := command(t, f.client); strings.Contains(got, "INBOX") {
		t.Fatal("new account inherited grant")
	}
	command(t, f.client, "disconnect", "gmail")
	if _, err := f.stored(); !errors.Is(err, vault.ErrNotFound) {
		t.Fatal("login left behind", err)
	}
	if _, err := os.Stat(f.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("permissions left behind", err)
	}
}

func TestGmailRefusesBadLogin(t *testing.T) {
	for _, tc := range []struct {
		name      string
		set       func(*fakeGoogle)
		want      error
		exchanges int
	}{
		{"state", func(f *fakeGoogle) { f.wrongState = true }, errState, 0},
		{"callback", func(f *fakeGoogle) { f.callbackScope = gmailScope + " openid" }, errScope, 0},
		{"wider", func(f *fakeGoogle) { f.scope = gmailScope + " https://www.googleapis.com/auth/gmail.send" }, errScope, 1},
		{"narrower", func(f *fakeGoogle) { f.scope = "https://www.googleapis.com/auth/gmail.metadata" }, errScope, 1},
		{"missing", func(f *fakeGoogle) { f.scope = "" }, errScope, 1},
		{"redirect", func(f *fakeGoogle) { f.redirectToken = true }, errGoogle, 1},
		{"web", func(f *fakeGoogle) {
			if err := os.WriteFile(f.file, []byte(`{"web":{"client_id":"other"}}`), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}, errDesktop, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGoogle(t)
			tc.set(f)
			if err := f.connect(); !errors.Is(err, tc.want) || f.exchanges != tc.exchanges {
				t.Fatalf("%v, exchanges %d", err, f.exchanges)
			}
			if _, err := f.stored(); !errors.Is(err, vault.ErrNotFound) {
				t.Fatal("saved failed login", err)
			}
		})
	}
}

func TestGmailRenewal(t *testing.T) {
	f := newGoogle(t)
	f.lifetime = 1
	if err := f.connect(); err != nil {
		t.Fatal(err)
	}
	f.lifetime = 3600
	command(t, f.client)
	if f.renewals != 1 || f.gets != 1 {
		t.Fatal("did not renew before reading")
	}
	f.retry, f.rotate = true, true
	command(t, f.client)
	if f.renewals != 2 || f.gets != 3 {
		t.Fatal("did not retry once after 401")
	}
	if stored, err := f.stored(); err != nil || !strings.Contains(stored, "test-refresh-2") || strings.Contains(stored, "test-refresh-1") {
		t.Fatal("rotation lost", err)
	}
	f.retry, f.revoked = true, true
	err := f.client.Command(t.Context(), nil, io.Discard)
	if !errors.Is(err, errRevoked) || strings.Contains(err.Error(), private) || !strings.Contains(err.Error(), "connect gmail") {
		t.Fatal(err)
	}
	if _, err := f.stored(); !errors.Is(err, vault.ErrNotFound) {
		t.Fatal("kept revoked login", err)
	}
}

func TestGmailRenewalRefusesChangedScope(t *testing.T) {
	f := newGoogle(t)
	f.lifetime = 1
	if err := f.connect(); err != nil {
		t.Fatal(err)
	}
	f.scope = "https://mail.google.com/"
	if err := f.client.Command(t.Context(), nil, io.Discard); !errors.Is(err, errScope) || f.gets != 0 {
		t.Fatal("used a wider login", err)
	}
	if _, err := f.stored(); !errors.Is(err, vault.ErrNotFound) {
		t.Fatal("kept wider login", err)
	}
}

func TestGmailAllowChecksEveryPage(t *testing.T) {
	f := newGoogle(t)
	if err := f.connect(); err != nil {
		t.Fatal(err)
	}
	f.get = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/labels" {
			t.Fatal("read mail before permission")
		}
		if r.URL.Query().Get("pageToken") == "next" {
			fmt.Fprint(w, `{"labels":[{"id":"Label_5","name":"Trips"},{"id":"Label_6","name":"Tax@Work"}]}`)
		} else {
			fmt.Fprint(w, `{"labels":[{"id":"Label_4","name":"Trips"}],"nextPageToken":"next"}`)
		}
	}
	if err := f.client.Command(t.Context(), []string{"allow", "gmail", "Trips", "--project", "orders"}, io.Discard); err == nil {
		t.Fatal("granted a label with an ambiguous name")
	}
	command(t, f.client, "allow", "gmail", "Tax@Work", "--project", "orders")
	if got := command(t, f.client); !strings.Contains(got, "Label_6") || strings.Contains(got, "Trips") {
		t.Fatal(got)
	}
}

func TestGmailWithoutBrowser(t *testing.T) {
	f := newGoogle(t)
	f.client.Browser = func(address string) error {
		if err := f.browser(address); err != nil {
			t.Fatal(err)
		}
		return errors.New("no browser")
	}
	var out bytes.Buffer
	err := f.client.Command(t.Context(), []string{"connect", "gmail", "--client", f.file}, &out)
	if err != nil || !strings.Contains(out.String(), googleAuthorize+"?") || !strings.Contains(out.String(), url.QueryEscape(f.redirect)) || strings.Contains(out.String(), "test-client-secret") {
		t.Fatalf("%v: %s", err, out.String())
	}
}
