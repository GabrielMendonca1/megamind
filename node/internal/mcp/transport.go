package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const maxRequest = 1 << 20
const maxReply = 8 << 20

const (
	protocolLegacy  = "2025-03-26"
	protocolCurrent = "2025-06-18"
)

func supported(v string) bool { return v == protocolCurrent || v == protocolLegacy }

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type Reply struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

func raw(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
func success(v any) Reply       { return Reply{Result: raw(v)} }
func rpcError(code int, message string) Reply {
	return Reply{Error: raw(map[string]any{"code": code, "message": message})}
}
func (r Reply) wire(id json.RawMessage) []byte {
	return raw(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Reply
	}{"2.0", id, r})
}

// Endpoint is the private loopback endpoint from api.json.
type Endpoint struct{ URL, Token string }

// Loopback reports whether address is the bare address of an API on this
// computer: the only place the daemon's token goes.
func Loopback(address string) bool {
	u, err := url.Parse(address)
	return err == nil && u.Scheme == "http" && u.Hostname() == "127.0.0.1" && u.Port() != "" && u.User == nil && u.Path == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

var localHTTP = &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type localError struct {
	Code    string `json:"error"`
	Message string `json:"message"`
	status  int
}

func (e *localError) Error() string { return fmt.Sprintf("local API: HTTP %d %s", e.status, e.Code) }

func (ep Endpoint) do(ctx context.Context, method, path string, in json.RawMessage, protocol string) (json.RawMessage, error) {
	if !Loopback(ep.URL) || ep.Token == "" {
		return nil, errors.New("invalid local API endpoint")
	}
	req, err := http.NewRequestWithContext(ctx, method, ep.URL+path, bytes.NewReader(in))
	if err != nil {
		return nil, errors.New("invalid local API request")
	}
	setHeaders(req, ep.Token, protocol)
	resp, err := localHTTP.Do(req)
	if err != nil {
		return nil, errors.New("local API unreachable")
	}
	defer resp.Body.Close()
	body, err := readReply(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		failure := &localError{status: resp.StatusCode}
		_ = json.Unmarshal(body, failure)
		return nil, failure
	}
	if len(body) > 0 && !json.Valid(body) {
		return nil, errors.New("invalid JSON from local API")
	}
	return body, nil
}

func setHeaders(req *http.Request, bearer, protocol string) {
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if protocol != "" {
		req.Header.Set("MCP-Protocol-Version", protocol)
	}
}

func readReply(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxReply+1))
	if err != nil || len(b) > maxReply {
		return nil, errors.New("invalid or oversized response")
	}
	return b, nil
}

// HubHTTPError conveys status only, never headers or a raw upstream body.
type HubHTTPError int

func (e HubHTTPError) Error() string { return fmt.Sprintf("hub: HTTP %d", e) }

// CallHub sends one RPC using the device bearer only on the registered hub
// request, asking for whole payloads (mm formats answers for its model). The
// client must use the daemon's no-redirect hub transport.
func CallHub(ctx context.Context, client *http.Client, endpoint, bearer, method string, params any) (Reply, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel() // hub tools can wait up to 50 s
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw(request{"2.0", raw(1), method, raw(params)})))
	if err != nil || req.URL.Scheme != "https" || req.URL.User != nil || bearer == "" {
		return Reply{}, errors.New("invalid hub endpoint")
	}
	setHeaders(req, bearer, protocolCurrent)
	req.Header.Set("X-Megamind-Format", "full")
	SayOutside(req)
	// Do not follow redirects even when a caller supplies a test HTTP client.
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return Reply{}, errors.New("hub unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Reply{}, HubHTTPError(resp.StatusCode)
	}
	body, err := readReply(resp.Body)
	if err != nil {
		return Reply{}, err
	}
	var r struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Reply
	}
	if bytes.Contains(body, []byte(bearer)) || json.Unmarshal(body, &r) != nil || r.JSONRPC != "2.0" || r.ID != 1 || (len(r.Result) == 0) == (len(r.Error) == 0) {
		return Reply{}, errors.New("invalid hub response")
	}
	return r.Reply, nil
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
