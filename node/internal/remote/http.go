// Package remote speaks the Megamind wire protocol: site OIDC and API
// (contract §2–§3) and the hub device routes (§5, §7, §8).
package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// RequestTimeout bounds every non-streaming call.
const RequestTimeout = 8 * time.Second

// StatusError is a non-2xx answer. Code is the contract error code if the
// body carried one.
type StatusError struct {
	Status int
	Code   string
	// Method and Path name the route (no query, no host). Flag is the hub
	// switch a feature_disabled answer names.
	Method, Path, Flag string
	// Message is the server's sentence for a person. Error leaves it out: it
	// comes from outside.
	Message string
}

func (e *StatusError) Error() string {
	msg := "Megamind request failed"
	if e.Path != "" {
		msg += ": " + e.Method + " " + e.Path
	}
	msg += fmt.Sprintf(" (%d", e.Status)
	if e.Code != "" {
		msg += " " + e.Code
	}
	if e.Flag != "" {
		msg += ", hub flag " + e.Flag + " is off"
	}
	return msg + ")"
}

// statusError reads the contract error body: {"error":"code"} or
// {"error":{"code":…}}, plus the flag of a feature_disabled answer.
// Older hubs send the flag only at the top level.
func statusError(req *http.Request, status int, raw []byte) *StatusError {
	var e struct {
		Error   any    `json:"error"`
		Flag    string `json:"flag"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &e)
	code, _ := e.Error.(string)
	flag := e.Flag
	if m, ok := e.Error.(map[string]any); ok {
		code, _ = m["code"].(string)
		if message, _ := m["message"].(string); message != "" {
			hint, _ := m["hint"].(string)
			e.Message = strings.TrimSpace(message + " " + hint)
		}
		if detail, ok := m["detail"].(map[string]any); ok {
			if nested, _ := detail["flag"].(string); safeFlag.MatchString(nested) {
				flag = nested
			}
		}
	}
	out := &StatusError{Status: status, Code: code, Method: req.Method, Path: req.URL.EscapedPath(), Message: e.Message}
	if code == "feature_disabled" && safeFlag.MatchString(flag) {
		out.Flag = flag
	}
	return out
}

var safeFlag = regexp.MustCompile(`^[A-Z0-9_]{1,64}$`)

// HTTPStatus returns the status of a StatusError, or 0.
func HTTPStatus(err error) int {
	if s, ok := errors.AsType[*StatusError](err); ok {
		return s.Status
	}
	return 0
}

// Denied reports a 401/403: the credential or membership is gone.
func Denied(err error) bool {
	s := HTTPStatus(err)
	return s == http.StatusUnauthorized || s == http.StatusForbidden
}

func init() {
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		tr.MaxIdleConns = 64
		tr.MaxIdleConnsPerHost = 32
		tr.IdleConnTimeout = 90 * time.Second
	}
}

// NewHTTPClient never follows redirects (contract: clients use registered
// URLs only) and uses the default transport's proxy, TLS, and pool settings.
func NewHTTPClient() *http.Client {
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if testTransport != nil {
		c.Transport = testTransport()
	}
	return c
}

// testTransport is set only in builds with the `testing` tag
// (trust_testing.go). Release builds never read MEGAMIND_TEST_CA.
var testTransport func() http.RoundTripper

// SafeHTTPS validates an absolute https URL with no credentials or fragment.
func SafeHTTPS(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, fmt.Errorf("not a safe https URL: %q", raw)
	}
	return u, nil
}

// ClientVersion is sent to the site and the hubs as Megamind-Mm-Version, so
// they can tell which mm calls them (the daemon sets it to its build version).
var ClientVersion string

var minVersion atomic.Pointer[func(min string)]

// OnMinVersion says what is called with a Megamind-Min-Mm answer: the site or a hub
// needs at least that mm. The daemon then updates at once (cmd/mm/update.go).
func OnMinVersion(f func(min string)) { minVersion.Store(&f) }

func sendVersion(req *http.Request) {
	if ClientVersion != "" {
		req.Header.Set("Megamind-Mm-Version", ClientVersion)
	}
}

func readMinVersion(resp *http.Response) {
	if min := resp.Header.Get("Megamind-Min-Mm"); min != "" {
		if f := minVersion.Load(); f != nil {
			(*f)(min)
		}
	}
}

type request struct {
	guarded bool
	full    bool
	method  string
	url     string
	bearer  string
	json    any
	form    url.Values
	out     any
	// An action gate needs an explicit 204, not a successful login page.
	requireNoContent bool
	// A server without news may answer 204 instead of JSON.
	allowNoContent bool
	// timeout replaces RequestTimeout for a long poll.
	timeout time.Duration
}

func do(ctx context.Context, client *http.Client, r request) error {
	limit := RequestTimeout
	if r.timeout > 0 {
		limit = r.timeout
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var body io.Reader
	contentType := ""
	switch {
	case r.json != nil:
		b, err := json.Marshal(r.json)
		if err != nil {
			return err
		}
		body, contentType = bytes.NewReader(b), "application/json"
	case r.form != nil:
		body, contentType = strings.NewReader(r.form.Encode()), "application/x-www-form-urlencoded"
	}
	req, err := http.NewRequestWithContext(ctx, r.method, r.url, body) // empty method means GET
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	if r.guarded {
		req.Header.Set("Megamind-Runtime-Guard", "v7")
	}
	if r.full {
		// mm reads whole payloads; the hub caps and strips only for models.
		req.Header.Set("X-Megamind-Format", "full")
	}
	if r.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+r.bearer)
	}
	sendVersion(req)
	SayOutside(req)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	readMinVersion(resp)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 || r.requireNoContent && resp.StatusCode != http.StatusNoContent {
		return statusError(req, resp.StatusCode, raw)
	}
	if r.out != nil && !(r.allowNoContent && resp.StatusCode == http.StatusNoContent) {
		if len(raw) == 0 {
			return errors.New("empty Megamind response")
		}
		if err := json.Unmarshal(raw, r.out); err != nil {
			return fmt.Errorf("invalid Megamind response: %w", err)
		}
	}
	return nil
}

type outsideKey struct{}

// Outside is a context for the calls of a session that read a chat or an email.
// The server takes what it writes as words from outside (docs/design/hive.md).
func Outside(ctx context.Context) context.Context {
	return context.WithValue(ctx, outsideKey{}, true)
}

// SayOutside adds the header when the call is of such a session.
func SayOutside(req *http.Request) {
	if req.Context().Value(outsideKey{}) != nil {
		req.Header.Set("Megamind-Outside", "1")
	}
}
