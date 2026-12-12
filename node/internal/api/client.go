package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"megamind/node/internal/paths"
)

// ErrNoDaemon means no reachable daemon owns this root.
var ErrNoDaemon = errors.New("mm daemon is not running")

// Client calls a running daemon.
type Client struct {
	Endpoint Endpoint
	HTTP     *http.Client
}

// Dial reads api.json and checks that the daemon answers.
func Dial(layout paths.Layout) (*Client, error) {
	data, err := os.ReadFile(layout.APIFile())
	if err != nil {
		return nil, ErrNoDaemon
	}
	var ep Endpoint
	if json.Unmarshal(data, &ep) != nil || ep.URL == "" || ep.Token == "" {
		return nil, ErrNoDaemon
	}
	u, err := url.Parse(ep.URL)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.User != nil || u.RequestURI() != "/" || u.Fragment != "" {
		return nil, ErrNoDaemon
	}
	c := &Client{Endpoint: ep, HTTP: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(ep.URL, "/")+"/v1/status", nil)
	if err != nil {
		return nil, ErrNoDaemon
	}
	req.Header.Set("Authorization", "Bearer "+ep.Token)
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, ErrNoDaemon
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, ErrNoDaemon
	}

	// The lock holder publishes its PID in api.json after acquiring the lock.
	// A stale endpoint or unrelated loopback service returning 200 is not enough.
	const statusLimit = 1 << 20
	var status struct {
		PID  int    `json:"pid"`
		Root string `json:"root"`
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, statusLimit+1))
	if err != nil || len(body) > statusLimit || json.Unmarshal(body, &status) != nil || ep.PID <= 0 || status.PID != ep.PID || status.Root != layout.Root {
		return nil, ErrNoDaemon
	}

	return c, nil
}

// Error is a local API failure.
type Error struct {
	Status  int
	Code    string `json:"error"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("mm daemon: %d %s", e.Status, e.Code)
}

// Do sends a JSON request and decodes a JSON answer into out.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	return c.do(ctx, "", method, path, in, out)
}

// DoForAccount sends the account captured by the caller. It does not fetch or
// retry with a different account if the daemon refuses the request.
func (c *Client) DoForAccount(ctx context.Context, account, method, path string, in, out any) error {
	return c.do(ctx, account, method, path, in, out)
}

func (c *Client) do(ctx context.Context, account, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Endpoint.URL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
	if account != "" {
		req.Header.Set("Megamind-Account", account)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		e := &Error{Status: resp.StatusCode}
		_ = json.Unmarshal(raw, e)
		return e
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}
