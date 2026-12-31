package channels

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"megamind/node/internal/remote"
	"megamind/node/internal/vault"
)

// The desktop app supplies an ID and secret, never a destination for a code
// or a token. In particular, do not take token_uri from the file.
const (
	googleAuthorize = "https://accounts.google.com/o/oauth2/v2/auth"
	googleToken     = "https://oauth2.googleapis.com/token"
	gmailScope      = "https://www.googleapis.com/auth/gmail.readonly"
	gmailKey        = "gmail.login"
)

var (
	errDesktop    = errors.New("use --client FILE with the JSON file of a Google desktop app")
	errState      = errors.New("the browser answered a different sign-in: connect Gmail again")
	errScope      = errors.New("Google did not grant exactly gmail.readonly: connect Gmail again with read-only access")
	errRevoked    = errors.New("Google withdrew access to Gmail: run mm channels connect gmail --client FILE again")
	errGoogle     = errors.New("Google did not answer as expected: try again in a moment")
	errGmailVault = errors.New("mm cannot use the Gmail login: unlock the vault and try again")
)

func (g *gmail) connect(ctx context.Context, dir, file string, browser func(string) error, out io.Writer) error {
	app, err := readDesktop(file)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "Give mm read-only access to Gmail.")
	form, err := authorize(ctx, app, browser, out)
	if err != nil {
		return err
	}
	g.login.App = app
	if err := g.exchange(ctx, form); err != nil {
		return err
	}
	// The person may have chosen a different Google account. Never let a
	// new login inherit even one label from the previous one.
	if err := save(dir, []grant{}); err != nil {
		return err
	}
	if err := g.store(); err != nil {
		return err
	}
	fmt.Fprintln(out, "Gmail connected. No project may read any label yet.")
	return nil
}

type desktop struct {
	ID     string `json:"client_id"`
	Secret string `json:"client_secret"`
}

func readDesktop(file string) (desktop, error) {
	var app struct {
		Installed desktop `json:"installed"`
	}
	const limit = 64 << 10
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return desktop{}, errDesktop
	}
	f, err := os.Open(file)
	if err != nil {
		return desktop{}, errDesktop
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &app) != nil {
		return desktop{}, errDesktop
	}
	d := app.Installed
	if d.ID == "" || len(d.ID) > 512 || len(d.Secret) > 512 || strings.ContainsAny(d.ID, " \r\n\t") {
		return desktop{}, errDesktop
	}
	return d, nil
}

func randomCode() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// authorize accepts one answer on the loopback port it just opened. The
// browser sees neither the verifier nor the result of exchanging the code.
func authorize(ctx context.Context, app desktop, browser func(string) error, out io.Writer) (url.Values, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, errors.New("mm could not open the local sign-in page: try again")
	}
	host := listener.Addr().String()
	redirect := "http://" + host + "/callback"
	state, verifier := randomCode(), randomCode()
	challenge := sha256.Sum256([]byte(verifier))
	query := url.Values{
		"client_id": {app.ID}, "redirect_uri": {redirect}, "response_type": {"code"},
		"scope": {gmailScope}, "access_type": {"offline"}, "prompt": {"consent"},
		"include_granted_scopes": {"false"},
		"state":                  {state}, "code_challenge_method": {"S256"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
	}
	type answer struct {
		code string
		err  error
	}
	done := make(chan answer, 1)
	callback := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Method != http.MethodGet || r.Host != host || r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		q, parseErr := url.ParseQuery(r.URL.RawQuery)
		a := answer{code: q.Get("code")}
		switch {
		case parseErr != nil || len(q["state"]) != 1 || q.Get("state") != state:
			a.err = errState
		case q.Has("error") || len(q["code"]) != 1 || a.code == "":
			a.err = errors.New("Google sign-in did not finish: connect Gmail again")
		case q.Has("scope") && (len(q["scope"]) != 1 || q.Get("scope") != gmailScope):
			a.err = errScope
		}
		select {
		case done <- a:
		default:
			w.WriteHeader(http.StatusConflict)
			return
		}
		if a.err != nil {
			w.WriteHeader(http.StatusBadRequest)
		}
		fmt.Fprintln(w, "You can close this tab. Return to mm to see the result.")
	}
	srv := &http.Server{Handler: http.HandlerFunc(callback), ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 16 << 10, ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = srv.Serve(listener) }()
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := srv.Shutdown(stop); err != nil {
			_ = srv.Close()
		}
	}()
	// A browser launcher can succeed even when no window opens.
	address := googleAuthorize + "?" + query.Encode()
	fmt.Fprintln(out, "Open this URL to sign in:\n"+address)
	if browser != nil {
		_ = browser(address)
	}
	select {
	case a := <-done:
		if a.err != nil {
			return nil, a.err
		}
		return url.Values{"grant_type": {"authorization_code"}, "code": {a.code}, "code_verifier": {verifier}, "redirect_uri": {redirect}}, nil
	case <-time.After(remote.LoginTimeout):
		return nil, errors.New("Google sign-in timed out: connect Gmail again")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Keep the whole login in one vault entry so that a rotated refresh token
// and the access token it came with are replaced together.
type gmailLogin struct {
	App     desktop   `json:"app"`
	Access  string    `json:"access_token"`
	Refresh string    `json:"refresh_token"`
	Expires time.Time `json:"expires"`
}

func (g *gmail) load() error {
	raw, err := g.vault.Get(gmailKey)
	if errors.Is(err, vault.ErrNotFound) {
		return errRevoked
	}
	if err != nil || json.Unmarshal([]byte(raw), &g.login) != nil || g.login.Refresh == "" || g.login.App.ID == "" {
		return errGmailVault
	}
	return nil
}

func (g *gmail) store() error {
	raw, err := json.Marshal(g.login)
	if err != nil || g.vault.Set(gmailKey, string(raw)) != nil {
		return errGmailVault
	}
	return nil
}

func (g *gmail) exchange(ctx context.Context, form url.Values) error {
	form.Set("client_id", g.login.App.ID)
	if g.login.App.Secret != "" {
		form.Set("client_secret", g.login.App.Secret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, googleToken, strings.NewReader(form.Encode()))
	if err != nil {
		return errGoogle
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.client.Do(req)
	if err != nil {
		return errGoogle
	}
	defer resp.Body.Close()
	var token struct {
		Access   string `json:"access_token"`
		Refresh  string `json:"refresh_token"`
		Type     string `json:"token_type"`
		Lifetime int    `json:"expires_in"`
		Scope    string `json:"scope"`
		Error    string `json:"error"`
	}
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &token) != nil {
		return errGoogle
	}
	if token.Error == "invalid_grant" && form.Get("grant_type") == "refresh_token" {
		return errRevoked
	}
	if resp.StatusCode != http.StatusOK || token.Error != "" {
		return errors.New("Google refused the sign-in: check the desktop app and connect Gmail again")
	}
	if token.Scope != gmailScope {
		return errScope
	}
	if !strings.EqualFold(token.Type, "Bearer") || token.Access == "" || token.Lifetime < 1 || token.Lifetime > 86400 {
		return errGoogle
	}
	if token.Refresh != "" {
		g.login.Refresh = token.Refresh
	}
	if g.login.Refresh == "" {
		return errors.New("Google did not grant lasting access: connect Gmail again")
	}
	g.login.Access = token.Access
	g.login.Expires = time.Now().Round(0).Add(time.Duration(token.Lifetime) * time.Second)
	return nil
}

func (g *gmail) renew(ctx context.Context) error {
	if err := g.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {g.login.Refresh}}); err != nil {
		if errors.Is(err, errRevoked) || errors.Is(err, errScope) {
			return g.forget(err)
		}
		return err
	}
	return g.store()
}

func (g *gmail) forget(reason error) error {
	g.login = gmailLogin{}
	if err := g.vault.Delete(gmailKey); err != nil {
		return errGmailVault
	}
	return reason
}
