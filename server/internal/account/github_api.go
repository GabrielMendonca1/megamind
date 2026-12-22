package account

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
)

type githubApp struct {
	id, slug, clientID, clientSecret, webhookSecret string
	key                                             *rsa.PrivateKey
	apiBase, webBase                                string
	http                                            *http.Client
}

func readGitHubSecretFile(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("secret file must be a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("secret file must not be accessible by group or others (0600 required)")
	}
	if info.Size() > maxBytes {
		return nil, errors.New("secret file exceeds size limit")
	}
	return os.ReadFile(path)
}

// LoadGitHub reads the GitHub App from the environment; nil if it is not set.
func LoadGitHub() (*githubApp, error) {
	names := []string{"GITHUB_APP_ID", "GITHUB_APP_SLUG", "GITHUB_APP_PRIVATE_KEY_FILE", "GITHUB_APP_CLIENT_ID", "GITHUB_APP_CLIENT_SECRET_FILE", "GITHUB_WEBHOOK_SECRET_FILE"}
	values := make([]string, len(names))
	for i, name := range names {
		values[i] = os.Getenv(name)
		if values[i] == "" {
			return nil, nil
		}
	}
	if id, err := strconv.ParseInt(values[0], 10, 64); err != nil || id <= 0 || !regexp.MustCompile(`^[a-zA-Z0-9-]+$`).MatchString(values[1]) {
		return nil, errors.New("invalid GitHub App ID or slug")
	}
	b, err := readGitHubSecretFile(values[2], 64<<10)
	if err != nil {
		return nil, err
	}
	p, rest := pem.Decode(b)
	var key *rsa.PrivateKey
	if p != nil && strings.TrimSpace(string(rest)) == "" {
		switch p.Type {
		case "RSA PRIVATE KEY":
			key, _ = x509.ParsePKCS1PrivateKey(p.Bytes)
		case "PRIVATE KEY":
			k, _ := x509.ParsePKCS8PrivateKey(p.Bytes)
			key, _ = k.(*rsa.PrivateKey)
		}
	}
	if key == nil || key.N.BitLen() < 2048 {
		return nil, errors.New("expected a GitHub App RSA private key of at least 2048 bits")
	}
	client, err := readGitHubSecretFile(values[4], 4<<10)
	if err != nil {
		return nil, err
	}
	webhook, err := readGitHubSecretFile(values[5], 4<<10)
	if err != nil {
		return nil, err
	}
	clientSecret, webhookSecret := strings.TrimSpace(string(client)), strings.TrimSpace(string(webhook))
	if clientSecret == "" || webhookSecret == "" {
		return nil, errors.New("empty GitHub App secret file")
	}
	return &githubApp{id: values[0], slug: values[1], clientID: values[3], key: key, clientSecret: clientSecret, webhookSecret: webhookSecret,
		apiBase: megamind.GitHubAPI, webBase: "https://github.com", http: &http.Client{Timeout: 8 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}}, nil
}

func (g *githubApp) jwt(now int64) string {
	claims := struct {
		Iss string `json:"iss"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
	}{g.id, now - 60, now + 540}
	message := raw64.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + raw64.EncodeToString([]byte(jsonText(claims)))
	digest := sha256.Sum256([]byte(message))
	sig, err := rsa.SignPKCS1v15(rand.Reader, g.key, crypto.SHA256, digest[:])
	must(err)
	return message + "." + raw64.EncodeToString(sig)
}

// Return only an opaque error: upstream response bodies and credentials never reach logs.
var (
	errGitHub         = errors.New("GitHub request failed")
	errGitHubNotFound = errors.New("GitHub resource not found")
	// errGitHubForbidden is a 403: for a user token on an org membership it
	// means the App lacks Organization permissions → Members: read.
	errGitHubForbidden = errors.New("GitHub request forbidden")
)

func (g *githubApp) request(ctx context.Context, method, target, bearer, contentType, body string, out any) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
	if err != nil {
		return false, errGitHub
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := g.http.Do(req)
	if err != nil {
		return false, errGitHub
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return false, errGitHubNotFound
	}
	if res.StatusCode == http.StatusForbidden {
		return false, errGitHubForbidden
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return false, errGitHub
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 2<<20+1))
	if err != nil || len(data) > 2<<20 || json.Unmarshal(data, out) != nil {
		return false, errGitHub
	}
	return strings.Contains(res.Header.Get("Link"), `rel="next"`), nil
}

func (g *githubApp) exchange(ctx context.Context, code, redirect string) (string, error) {
	var token struct {
		AccessToken string `json:"access_token"`
	}
	if code == "" {
		return "", errGitHub
	}
	_, err := g.request(ctx, "POST", g.webBase+"/login/oauth/access_token", "", "application/x-www-form-urlencoded", url.Values{
		"client_id": {g.clientID}, "client_secret": {g.clientSecret}, "code": {code}, "redirect_uri": {redirect},
	}.Encode(), &token)
	if err != nil || token.AccessToken == "" {
		return "", errGitHub
	}
	return token.AccessToken, nil
}

type githubAccount struct {
	Login string `json:"login"`
	ID    int64  `json:"id"`
	Type  string `json:"type"`
}
type githubInstallation struct {
	ID      int64         `json:"id"`
	Account githubAccount `json:"account"`
}

func (g *githubApp) installation(ctx context.Context, now, id int64) (githubInstallation, error) {
	var actual githubInstallation
	_, err := g.request(ctx, http.MethodGet, g.apiBase+"/app/installations/"+strconv.FormatInt(id, 10), g.jwt(now), "", "", &actual)
	return actual, err
}

type githubOrg struct {
	Login            string
	ID, Installation int64
}

// userInstallations lists the App installations the user can reach. It is
// the official source for "where is the App": org memberships are invisible
// to an App user token until the App is installed in that org.
func (g *githubApp) userInstallations(ctx context.Context, token string) ([]githubInstallation, error) {
	var out []githubInstallation
	for page := 1; ; page++ {
		var result struct{ Installations []githubInstallation }
		if page > 100 {
			return nil, errGitHub
		}
		next, err := g.request(ctx, "GET", g.apiBase+"/user/installations?per_page=100&page="+strconv.Itoa(page), token, "", "", &result)
		if err != nil {
			return nil, err
		}
		out = append(out, result.Installations...)
		if !next {
			return out, nil
		}
	}
}

// orgAdmin proves the user administers org through the user's own token.
// Not found means not a member (or the App is not installed there); a 403
// means the App lacks Members: read and surfaces as errGitHubForbidden.
func (g *githubApp) orgAdmin(ctx context.Context, token, login string) (bool, string, error) {
	var m struct {
		State, Role  string
		Organization githubAccount
	}
	_, err := g.request(ctx, "GET", g.apiBase+"/user/memberships/orgs/"+url.PathEscape(login), token, "", "", &m)
	if errors.Is(err, errGitHubNotFound) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	return m.State == "active" && m.Role == "admin" && strings.EqualFold(m.Organization.Login, login), m.Organization.Login, nil
}

// organizations lists the orgs that already have the App and that the user
// administers. Orgs without the App are reached through "install in a new
// organization" (GitHub's own install page), never guessed here.
// missingMembers reports installations whose admin check got a 403 (the App
// lacks Members: read there): they stay unselectable, and the new-install
// path stays available.
func (g *githubApp) organizations(ctx context.Context, token string) (orgs []githubOrg, missingMembers bool, err error) {
	installs, err := g.userInstallations(ctx, token)
	if err != nil {
		return nil, false, err
	}
	for _, i := range installs {
		if i.ID <= 0 || i.Account.ID <= 0 || i.Account.Login == "" || i.Account.Type != "Organization" {
			continue
		}
		admin, login, err := g.orgAdmin(ctx, token, i.Account.Login)
		if errors.Is(err, errGitHubForbidden) {
			missingMembers = true
			continue
		}
		if err != nil {
			return nil, false, err
		}
		if admin {
			orgs = append(orgs, githubOrg{Login: login, ID: i.Account.ID, Installation: i.ID})
		}
	}
	return orgs, missingMembers, nil
}

type githubToken struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (g *githubApp) mint(ctx context.Context, now, id int64) (githubToken, error) {
	var token githubToken
	_, err := g.request(ctx, "POST", g.apiBase+"/app/installations/"+strconv.FormatInt(id, 10)+"/access_tokens", g.jwt(now), "application/json", `{"permissions":{"metadata":"read"}}`, &token)
	if err != nil || token.Token == "" || !token.ExpiresAt.After(time.Unix(now, 0)) {
		return githubToken{}, errGitHub
	}
	return token, nil
}
