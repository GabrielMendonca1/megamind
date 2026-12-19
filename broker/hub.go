package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxHubResponse = 4 << 20
const upstreamTimeout = -1
const upstreamBusy = -2
const upstreamLocal = -3

var (
	errHubBusy         = errors.New("Limite global de chamadas aos hubs atingido (recusa local).")
	errReconnect       = errors.New("Reconecte o conector Megamind para vincular esta empresa novamente.")
	errHub             = errors.New("O hub da empresa não respondeu corretamente. Tente novamente.")
	errHubTimeout      = errors.New("Tempo limite excedido ao consultar o hub.")
	errHubRateLimited  = errors.New("O hub limitou as chamadas deste conector. Aguarde um minuto e tente de novo.")
	errRefreshUpstream = fmt.Errorf("%w", errReconnect)
)

type identity struct {
	UserID string `json:"user_id,omitempty"`
	Handle string `json:"handle,omitempty"`
	Name   string `json:"name,omitempty"`
}
type hubLink struct {
	Access        string   `json:"access"`
	Refresh       string   `json:"refresh"`
	Client        string   `json:"client"`
	Identity      identity `json:"identity"`
	TokenEndpoint string   `json:"token_endpoint,omitempty"`
}

type hubAS struct {
	Issuer    string `json:"issuer"`
	Authorize string `json:"authorization_endpoint"`
	Token     string `json:"token_endpoint"`
	Register  string `json:"registration_endpoint"`
}

// The configured base is the hub trust boundary, not a guessed OAuth issuer.
// Discovery must not send codes, tokens, or client registration elsewhere.
func (c company) discoveryURL(raw string) (*url.URL, bool) {
	u, ok := webURL(raw, true)
	return u, ok && u.Scheme+"://"+u.Host == c.Issuer
}

func (b *broker) discoverHub(ctx context.Context, c company) (hubAS, error) {
	var resource struct {
		URL     string   `json:"resource"`
		Servers []string `json:"authorization_servers"`
	}
	status := b.upstream(ctx, c.Issuer+prm+c.Prefix+"/mcp", "", "", nil, &resource)
	if err := localHubError(ctx, status); err != nil {
		return hubAS{}, err
	}
	if status != http.StatusOK || resource.URL != c.MCP {
		return hubAS{}, errHub
	}
	// This hub contract advertises a single AS, on its own configured origin.
	if len(resource.Servers) != 1 {
		return hubAS{}, errHub
	}
	issuer := resource.Servers[0]
	u, ok := c.discoveryURL(issuer)
	if !ok || u.ForceQuery || u.RawQuery != "" || u.RawPath != "" || (u.Path != "" && !prefixPath.MatchString(u.Path)) {
		return hubAS{}, errHub
	}
	var meta hubAS
	status = b.upstream(ctx, c.Issuer+as+u.Path, "", "", nil, &meta)
	if err := localHubError(ctx, status); err != nil {
		return hubAS{}, err
	}
	if status != http.StatusOK || meta.Issuer != issuer {
		return hubAS{}, errHub
	}
	for _, endpoint := range []string{meta.Authorize, meta.Token, meta.Register} {
		if _, ok := c.discoveryURL(endpoint); !ok {
			return hubAS{}, errHub
		}
	}
	return meta, nil
}

func (b *broker) hubClient(ctx context.Context, idx int, meta hubAS, target string) (string, error) {
	lock := b.hubDCR[b.connector(ctx).audienceIndex()][idx]
	select {
	case lock <- struct{}{}:
		defer func() { <-lock }()
	case <-ctx.Done():
		return "", errHubTimeout
	}
	endpoint := meta.Register
	key := meta.Issuer + "\x00" + endpoint + "\x00" + target
	var id string
	var registeredAt int64
	err := b.db.QueryRowContext(ctx, `SELECT id,registered_at FROM hub_clients WHERE endpoint=?`, key).Scan(&id, &registeredAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	// Hubs can remove inactive clients after 24h. Existing links keep their own client ID.
	if err == nil && time.Since(time.Unix(registeredAt, 0)) < 12*time.Hour {
		return id, nil
	}
	none := "none"
	data, _ := json.Marshal(registration{Name: "Megamind broker", Redirects: []string{target}, Auth: &none, Grants: []string{"authorization_code", "refresh_token"}, Responses: []string{"code"}})
	var out registered
	code := b.upstream(ctx, endpoint, "application/json", "", bytes.NewReader(data), &out)
	if code != 201 || out.ID == "" || len(out.ID) > 1024 {
		return "", errHub
	}
	_, err = b.db.ExecContext(ctx, `INSERT INTO hub_clients(endpoint,id,registered_at) VALUES (?,?,?) ON CONFLICT(endpoint) DO UPDATE SET id=excluded.id,registered_at=excluded.registered_at`, key, out.ID, time.Now().Unix())
	return out.ID, err
}

func (b *broker) exchange(ctx context.Context, c company, endpoint, client string, form url.Values) (hubLink, error) {
	if _, ok := c.discoveryURL(endpoint); !ok {
		return hubLink{}, errReconnect
	}
	form.Set("client_id", client)
	form.Set("resource", c.MCP)
	var out tokens
	status := b.upstream(ctx, endpoint, "application/x-www-form-urlencoded", "", strings.NewReader(form.Encode()), &out)
	if err := localHubError(ctx, status); err != nil {
		return hubLink{}, err
	}
	if status != 200 || !strings.EqualFold(out.Type, "Bearer") || out.Access == "" || out.Refresh == "" || len(out.Access) > 4096 || len(out.Refresh) > 4096 {
		return hubLink{}, errRefreshUpstream
	}
	return hubLink{Access: out.Access, Refresh: out.Refresh, Client: client, TokenEndpoint: endpoint}, nil
}

func localHubError(ctx context.Context, status int) error {
	switch status {
	case upstreamBusy:
		return errHubBusy
	case upstreamLocal:
		if ctx.Err() != nil {
			return errHubTimeout
		}
		return errHub
	}
	return nil
}

type oauthBudgetKey struct{}

// Login and refresh have distinct reservations per connector audience.
func (b *broker) reserveOAuth(ctx context.Context) (context.Context, func(), error) {
	return b.reserveHubOAuthPool(ctx, b.oauthCalls[b.connector(ctx).audienceIndex()])
}

func (b *broker) reserveHubOAuthPool(ctx context.Context, pool chan struct{}) (context.Context, func(), error) {
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	select {
	case pool <- struct{}{}:
		release := func() { <-pool }
		if wait.Err() != nil {
			release()
			return nil, nil, errHubBusy
		}
		return context.WithValue(ctx, oauthBudgetKey{}, b), release, nil
	case <-wait.Done():
		return nil, nil, errHubBusy
	}
}

func (b *broker) upstream(ctx context.Context, endpoint, contentType, access string, body io.Reader, out any) int {
	if ctx.Err() != nil {
		return upstreamLocal
	}
	if ctx.Value(oauthBudgetKey{}) != b && ctx.Value(identityBudgetKey{}) != true {
		select {
		case b.hubCalls <- struct{}{}:
			defer func() { <-b.hubCalls }()
		default:
			return upstreamBusy
		}
	}
	method := http.MethodPost
	if body == nil {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return upstreamLocal
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	if access != "" {
		req.Header.Set("Authorization", "Bearer "+access)
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", oldProtocol)
	}
	resp, err := b.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return upstreamLocal
		}
		if timedOut(err) {
			return upstreamTimeout
		}
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return resp.StatusCode
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxHubResponse+1))
	if err != nil && ctx.Err() != nil {
		return upstreamLocal
	}
	if timedOut(err) {
		return upstreamTimeout
	}
	if err != nil || len(data) > maxHubResponse || json.Unmarshal(data, out) != nil {
		return 0
	}
	return resp.StatusCode
}

func timedOut(err error) bool {
	var networkErr net.Error
	return errors.As(err, &networkErr) && networkErr.Timeout()
}

type hubReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

func (b *broker) hubRPC(ctx context.Context, c company, access, method string, params any) (hubReply, int) {
	input := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
	if params != nil {
		input["params"] = params
	}
	body, err := json.Marshal(input)
	if err != nil {
		return hubReply{}, 0
	}
	var out hubReply
	status := b.upstream(ctx, c.MCP, "application/json", access, bytes.NewReader(body), &out)
	if status == 200 && (out.JSONRPC != "2.0" || string(out.ID) != "1" || (len(out.Result) == 0) == (len(out.Error) == 0)) {
		return hubReply{}, 0
	}
	return out, status
}

type callParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

func (b *broker) identify(ctx context.Context, c company, access string) identity {
	// v6 has no read-only self endpoint; hello returns "you". Probe once per link,
	// with an idle session, rather than leaving a new session on each empresas call.
	who, _ := b.identifyHub(ctx, c, access)
	return who
}

func (b *broker) identifyHub(ctx context.Context, c company, access string) (identity, error) {
	reply, status := b.hubRPC(ctx, c, access, "tools/call", helloParams(randomSecret()))
	if status != http.StatusOK {
		return identity{}, errHub
	}
	return identityFromHello(reply), nil
}

// brokerSession derives the broker's own idle session UUID for a key.
func brokerSession(sessionKey string) string {
	id := digest(sessionKey)[:16]
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func helloParams(sessionKey string) callParams {
	return callParams{Name: "hello", Arguments: map[string]any{
		"session_id": brokerSession(sessionKey), "project_id": "megamind-broker", "harness": "desktop", "label": "Megamind broker", "idle": true,
	}}
}

func identityFromHello(reply hubReply) identity {
	var result struct {
		IsError bool                          `json:"isError"`
		Content []struct{ Type, Text string } `json:"content"`
	}
	if json.Unmarshal(reply.Result, &result) != nil || result.IsError {
		return identity{}
	}
	for _, item := range result.Content {
		var payload struct {
			You     identity `json:"you"`
			Session struct {
				OwnerID string `json:"owner_id"`
			} `json:"session"`
		}
		if item.Type == "text" && json.Unmarshal([]byte(item.Text), &payload) == nil {
			// owner_id is filled by the hub from the authenticated PocketBase account.
			payload.You.UserID = payload.Session.OwnerID
			return payload.You
		}
	}
	return identity{}
}

func (b *broker) getLink(ctx context.Context, grant string, c company) (hubLink, error) {
	var data []byte
	err := b.db.QueryRowContext(ctx, `SELECT l.sealed FROM links l JOIN grants g ON g.id=l.grant_id WHERE l.grant_id=? AND l.company=? AND g.expires>?`, grant, c.ID, time.Now().Unix()).Scan(&data)
	if err != nil {
		return hubLink{}, errReconnect
	}
	link, err := b.unseal(grant, c, data)
	if err != nil || link.Access == "" {
		return hubLink{}, errReconnect
	}
	return link, nil
}

func (b *broker) relay(ctx context.Context, grant string, c company, method string, params any) (hubReply, error) {
	n, release := b.grantCalls.take(grant, 1)
	if n == 0 {
		return hubReply{}, errors.New("Limite de chamadas simultâneas desta conexão atingido.")
	}
	defer release()
	return b.relayHub(ctx, grant, c, method, params)
}

type identityBudgetKey struct{}

func (b *broker) identityHello(ctx context.Context, grant string, c company) (hubReply, error) {
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	release, ok := b.grantCalls.waitTake(wait, grant)
	if !ok {
		return hubReply{}, errHubTimeout
	}
	defer release()
	select {
	case b.identityCalls <- struct{}{}:
		defer func() { <-b.identityCalls }()
	case <-wait.Done():
		return hubReply{}, errHubTimeout
	}
	if wait.Err() != nil {
		return hubReply{}, errHubTimeout
	}
	return b.relayHub(context.WithValue(ctx, identityBudgetKey{}, true), grant, c, "tools/call", helloParams(grant+"\x00"+c.ID))
}

func (b *broker) relayHub(ctx context.Context, grant string, c company, method string, params any) (hubReply, error) {
	link, err := b.getLink(ctx, grant, c)
	if err != nil {
		return hubReply{}, err
	}
	reply, status := b.hubRPC(ctx, c, link.Access, method, params)
	if status == http.StatusUnauthorized {
		link, err = b.refreshLink(ctx, grant, c, link.Access)
		if err != nil {
			return hubReply{}, err
		}
		reply, status = b.hubRPC(ctx, c, link.Access, method, params)
		if status == http.StatusUnauthorized {
			return hubReply{}, errReconnect
		}
	}
	if err := localHubError(ctx, status); err != nil {
		return hubReply{}, err
	}
	if status == upstreamTimeout {
		return hubReply{}, errHubTimeout
	}
	if status == http.StatusTooManyRequests {
		return hubReply{}, errHubRateLimited
	}
	if status != http.StatusOK {
		return hubReply{}, errHub
	}
	return reply, nil
}

func (b *broker) refreshLink(ctx context.Context, grant string, c company, used string) (_ hubLink, refreshErr error) {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(grant + "/" + c.ID))
	audience := b.connector(ctx).audienceIndex()
	locks := &b.refresh[audience]
	lock := locks[hash.Sum32()%uint32(len(locks))]
	select {
	case lock <- struct{}{}:
		defer func() { <-lock }()
	case <-ctx.Done():
		return hubLink{}, errHubTimeout
	}
	if ctx.Err() != nil {
		return hubLink{}, errHubTimeout
	}
	current, err := b.getLink(ctx, grant, c)
	if err != nil || current.Access != used {
		return current, err
	}
	var cooling bool
	if err := b.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM hub_refresh_backoff WHERE grant_id=? AND company=? AND until>?)`, grant, c.ID, time.Now().UnixMilli()).Scan(&cooling); err != nil || cooling {
		return hubLink{}, errReconnect
	}
	defer func() {
		if refreshErr != errRefreshUpstream {
			return
		}
		refreshErr = errReconnect
		save, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_, _ = b.db.ExecContext(save, `INSERT INTO hub_refresh_backoff(grant_id,company,until) SELECT grant_id,company,? FROM links WHERE grant_id=? AND company=? ON CONFLICT(grant_id,company) DO UPDATE SET until=excluded.until`, time.Now().Add(30*time.Second).UnixMilli(), grant, c.ID)
	}()
	oauthCtx, release, err := b.reserveHubOAuthPool(ctx, b.refreshCalls[audience])
	if err != nil {
		return hubLink{}, err
	}
	defer release()
	// A downstream disconnect must not interrupt a refresh once it starts:
	// the hub may already have rotated the only usable refresh token.
	deadline := time.Now().Add(12 * time.Second)
	if parent, ok := ctx.Deadline(); ok && parent.Before(deadline) {
		deadline = parent
	}
	refreshCtx, cancel := context.WithDeadline(context.WithoutCancel(oauthCtx), deadline)
	defer cancel()
	endpoint := current.TokenEndpoint
	if endpoint == "" {
		// Links from before discovery did not persist the token endpoint.
		meta, err := b.discoverHub(refreshCtx, c)
		if err != nil {
			if err == errHub {
				return hubLink{}, errRefreshUpstream
			}
			return hubLink{}, err
		}
		endpoint = meta.Token
	}
	fresh, err := b.exchange(refreshCtx, c, endpoint, current.Client, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {current.Refresh}})
	if err != nil {
		return hubLink{}, err
	}
	fresh.Identity = current.Identity
	sealed, err := b.seal(grant, c, fresh)
	if err != nil {
		return hubLink{}, errReconnect
	}
	saveCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer stop()
	res, err := b.db.ExecContext(saveCtx, `UPDATE links SET sealed=? WHERE grant_id=? AND company=?`, sealed, grant, c.ID)
	if err != nil {
		return hubLink{}, errReconnect
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return hubLink{}, errReconnect
	}
	return fresh, nil
}
