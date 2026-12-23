package megamind

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// A personal agent (account/agents.go) in this company. Its person approves it
// once, on the server. On its first use here it gets the two rows
// a connector signing in to this company alone gets, a device and an operator
// grant with the scope owner, and from there on it is a client like any other.

// Connection is an agent a person approved on the server, which checks it
// before every call.
type Connection struct {
	ID, Account string
	Client      string // the name the client gave itself
}

// Profile is who a connection is in this company.
type Profile struct {
	UserID   string   `json:"user_id"`
	Handle   string   `json:"handle"`
	Name     string   `json:"name"`
	Features []string `json:"-"`
}

const connectionFor = 100 * 365 * 24 * time.Hour // the server ends it

func connectorLabel(client string) string {
	const prefix, suffix = "OAuth connector: ", " (não verificado)"
	name := []rune(client)
	return prefix + string(name[:min(len(name), 80-len([]rune(prefix+suffix)))]) + suffix
}

// connected is the member behind conn and its device row, made on first use. A
// row that was revoked is never made again: the person ended the connection in
// this company, or left it.
func (c *Company) connected(conn Connection) (user, device *core.Record, f *omniFailure) {
	member, err := memberFind(c.app, "account", conn.Account)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, omniFail("not_a_member")
	}
	if err != nil {
		return nil, nil, omniFail("upstream_unavailable")
	}
	if user, f = omniCurrentUser(c.app, member.GetString("user")); f != nil {
		return nil, nil, f
	}
	hash := conn.hash()
	find := func(app core.App) (*core.Record, error) { return connectionDevice(app, hash) }
	if device, err = find(c.app); errors.Is(err, sql.ErrNoRows) {
		err = c.app.RunInTransaction(func(tx core.App) error {
			if device, err = find(tx); !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if f := memberCheck(tx, user.Id); f != nil {
				return f
			}
			device, err = connectionRows(tx, conn, user.Id, hash)
			return err
		})
	}
	if err != nil {
		if !errors.As(err, &f) {
			c.app.Logger().Error("connector failed", "error", err)
			f = omniFail("upstream_unavailable")
		}
		return nil, nil, f
	}
	if device.GetString("owner") != user.Id || omniDeviceStatus(device) != "active" {
		return nil, nil, omniFail("unauthenticated")
	}
	return user, device, nil
}

func connectionRows(tx core.App, conn Connection, owner, hash string) (*core.Record, error) {
	now := time.Now()
	client, err := omniOperatorNew(tx, "mm_oauth_clients")
	if err != nil {
		return nil, err
	}
	name := []rune(conn.Client)
	client.Set("client_id", conn.ID)
	client.Set("client_name", string(name[:min(len(name), 60)]))
	client.Set("redirect_uris", []string{BaseURL(tx)}) // required; this company never redirects for it
	client.Set("registered_at", now)
	client.Set("last_used_at", now)
	if err := tx.Save(client); err != nil {
		return nil, err
	}
	device, err := omniOperatorNew(tx, "mm_devices")
	if err != nil {
		return nil, err
	}
	device.Set("owner", owner)
	device.Set("label", connectorLabel(conn.Client))
	device.Set("credential_hash", hash)
	device.Set("source", "oauth")
	device.Set("oauth_audience", BaseURL(tx)) // no address of this company
	device.Set("oauth_client", client.Id)
	device.Set("created_at", now)
	device.Set("expires_at", now.Add(connectionFor))
	if err := tx.Save(device); err != nil {
		return nil, err
	}
	return device, omniOperatorReplace(tx, owner, client, []string{omniOwnerScope}, now)
}

// hash is the credential of the connection's row: of something no bearer can
// be (omniDeviceBearer).
func (c Connection) hash() string { return omniHash("connection\x00" + c.ID) }

func connectionDevice(app core.App, hash string) (*core.Record, error) {
	return app.FindFirstRecordByFilter("mm_devices", "credential_hash = {:hash}", dbx.Params{"hash": hash})
}

// Ended reports whether conn was ended in this company alone.
func (c *Company) Ended(conn Connection) (bool, error) {
	_, leave, ok := c.enter(context.Background())
	if !ok {
		return false, omniFail("upstream_unavailable")
	}
	defer leave()
	device, err := connectionDevice(c.app, conn.hash())
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && omniDeviceStatus(device) != "active", err
}

// Connector is an agent that signed in to this company alone, at the company's
// own address.
type Connector struct {
	ID, Name, Redirect string
	Connected, Used    time.Time
}

// Connectors are the live ones of an account.
func (c *Company) Connectors(account string) ([]Connector, error) {
	_, leave, ok := c.enter(context.Background())
	if !ok {
		return nil, omniFail("upstream_unavailable")
	}
	defer leave()
	member, err := memberFind(c.app, "account", account)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	devices, err := c.app.FindRecordsByFilter("mm_devices", "owner = {:u} && source = 'oauth' && revoked_at = '' && oauth_audience != {:own}", "-created_at", 0, 0,
		dbx.Params{"u": member.GetString("user"), "own": BaseURL(c.app)})
	if err != nil {
		return nil, err
	}
	var out []Connector
	for _, d := range devices {
		if omniDeviceStatus(d) != "active" {
			continue
		}
		k := Connector{ID: d.Id, Name: d.GetString("label"), Connected: d.GetDateTime("created_at").Time(), Used: d.GetDateTime("last_used_at").Time()}
		if client, err := c.app.FindRecordById("mm_oauth_clients", d.GetString("oauth_client")); err == nil {
			k.Name = client.GetString("client_name")
			if redirects := omniStringList(client, "redirect_uris"); len(redirects) > 0 {
				k.Redirect = redirects[0]
			}
		}
		out = append(out, k)
	}
	return out, nil
}

// EndConnector ends one of Connectors, with its grant.
func (c *Company) EndConnector(account, id string) error {
	_, leave, ok := c.enter(context.Background())
	if !ok {
		return omniFail("upstream_unavailable")
	}
	defer leave()
	return c.app.RunInTransaction(func(tx core.App) error {
		member, err := memberFind(tx, "account", account)
		if err != nil {
			return omniFail("not_found")
		}
		d, err := tx.FindRecordById("mm_devices", id)
		if err != nil || d.GetString("owner") != member.GetString("user") || d.GetString("source") != "oauth" {
			return omniFail("not_found")
		}
		client, err := tx.FindRecordById("mm_oauth_clients", d.GetString("oauth_client"))
		if err != nil {
			return omniFail("not_found")
		}
		now := time.Now()
		if err := omniOperatorReplace(tx, d.GetString("owner"), client, nil, now); err != nil {
			return err
		}
		return omniOperatorDisconnect(tx, d.GetString("owner"), client.GetString("client_id"), now)
	})
}

// Disconnect ends conn in this company.
func (c *Company) Disconnect(conn Connection) error {
	_, leave, ok := c.enter(context.Background())
	if !ok {
		return omniFail("upstream_unavailable")
	}
	defer leave()
	return c.app.RunInTransaction(func(tx core.App) error {
		member, err := memberFind(tx, "account", conn.Account)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		grant, err := omniOperatorGrant(tx, member.GetString("user"), conn.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return omniOperatorRevokeGrant(tx, grant.GetString("actor"), grant.Id, time.Now())
	})
}

// request runs one MCP request as conn. The failure is of the connection or of
// the company, never of the tool.
func (c *Company) request(ctx context.Context, conn Connection, method string, params any) (map[string]any, *omniFailure) {
	user, device, f := c.connected(conn)
	if f != nil {
		return nil, f
	}
	// The catalog is read before each call and costs nothing: it does not count.
	if method == "tools/call" && !c.devices.authenticated.allow(time.Now(), []string{"mcp:" + device.Id}, []int{omniMCPRequestsPerMin}) {
		return nil, omniFail("rate_limited")
	}
	omniTouchDevice(c.app, device)
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, omniFail("invalid_request")
	}
	reply, f := omniMCPAnswer(omniScope{app: c.app, user: user, device: device, done: ctx.Done()},
		omniRPC{ID: json.RawMessage("1"), Method: method, Params: raw}, omniProtocolLegacy, "", func(time.Duration) {})
	if f != nil {
		return nil, f
	}
	result, ok := reply["result"].(map[string]any)
	if !ok {
		return nil, omniFail("unknown_tool")
	}
	return result, nil
}

// session is the connection's own session here, registered before each call: it
// is who a message comes from and where an answer goes.
func (c *Company) session(ctx context.Context, conn Connection) (string, *omniFailure) {
	sum := omniHash(conn.ID + "\x00" + Tenant(c.app))
	id := fmt.Sprintf("%s-%s-4%s-a%s-%s", sum[:8], sum[8:12], sum[13:16], sum[17:20], sum[20:32])
	_, f := c.request(ctx, conn, "tools/call", map[string]any{"name": "hello", "arguments": map[string]any{
		"session_id": id, "harness": "desktop", "label": conn.label(), "idle": true}})
	return id, f
}

// label is what other people see a message comes through: the agent's name for
// itself, without the marks that delimit a delivery label.
func (c Connection) label() string {
	name := strings.Map(func(r rune) rune {
		if strings.ContainsRune("[]()·", r) {
			return -1
		}
		return r
	}, c.Client)
	runes := []rune(strings.Join(strings.Fields(name), " "))
	return string(runes[:min(len(runes), 60)]) + " (personal agent)"
}

// Call runs a tool of the catalog and returns its answer for the model. A
// refusal is a *Failure.
func (c *Company) Call(ctx context.Context, conn Connection, tool string, args map[string]any) (string, error) {
	ctx, leave, ok := c.enter(ctx)
	if !ok {
		return "", omniFail("upstream_unavailable")
	}
	defer leave()
	session, f := c.session(ctx, conn)
	if f != nil {
		return "", f
	}
	if args == nil {
		args = map[string]any{}
	}
	result, f := c.request(ctx, conn, "tools/call", map[string]any{"name": tool, "arguments": args, "_meta": map[string]any{omniMCPSessionMeta: session}})
	if f != nil {
		return "", f
	}
	content, _ := result["content"].([]map[string]string)
	if len(content) == 0 {
		return "", omniFail("upstream_failure")
	}
	if result["isError"] == true {
		var refused struct {
			Error *omniFailure `json:"error"`
		}
		if json.Unmarshal([]byte(content[0]["text"]), &refused) != nil || refused.Error == nil {
			return "", omniFail("upstream_failure")
		}
		return "", refused.Error
	}
	return content[0]["text"], nil
}

// Tools is the catalog this person has here.
func (c *Company) Tools(ctx context.Context, conn Connection) ([]map[string]any, error) {
	ctx, leave, ok := c.enter(ctx)
	if !ok {
		return nil, omniFail("upstream_unavailable")
	}
	defer leave()
	result, f := c.request(ctx, conn, "tools/list", nil)
	if f != nil {
		return nil, f
	}
	tools, _ := result["tools"].([]map[string]any)
	return tools, nil
}

func (c *Company) Profile(ctx context.Context, conn Connection) (Profile, error) {
	_, leave, ok := c.enter(ctx)
	if !ok {
		return Profile{}, omniFail("upstream_unavailable")
	}
	defer leave()
	user, _, f := c.connected(conn)
	if f != nil {
		return Profile{}, f
	}
	features := omniFeatures(c.app)
	return Profile{UserID: user.Id, Handle: omniChatHandleOf(c.app, user), Name: omniOwnerName(user), Features: slices.Sorted(slices.Values(features))}, nil
}

// Events reads the company's event log as conn may see it. The membership is
// checked again after a wait: who left while waiting reads nothing.
func (c *Company) Events(ctx context.Context, conn Connection, q EventQuery) (EventPage, error) {
	ctx, leave, ok := c.enter(ctx)
	if !ok {
		return EventPage{}, omniFail("upstream_unavailable")
	}
	defer leave()
	user, device, f := c.connected(conn)
	if f != nil {
		return EventPage{}, f
	}
	page, f := omniEventFeed(omniScope{app: c.app, user: user, device: device, done: ctx.Done()}, q)
	if f == nil && q.Wait > 0 {
		_, _, f = c.connected(conn)
	}
	if f != nil {
		return EventPage{}, f
	}
	return page, nil
}

// MachineUser is the user here of an account that may operate the company's
// machines now: a listed operator, or every member with VM_MEMBERS=1.
func (c *Company) MachineUser(account string, listed bool) (string, error) {
	member, err := memberFind(c.app, "account", account)
	if errors.Is(err, sql.ErrNoRows) {
		return "", omniFail("not_a_member")
	}
	if err != nil {
		return "", omniFail("upstream_unavailable")
	}
	user, f := omniCurrentUser(c.app, member.GetString("user"))
	if f != nil {
		return "", f
	}
	if user.GetString("role") == "readonly" || !listed && !vmMembers(c.app) {
		return "", omniFail("forbidden")
	}
	return user.Id, nil
}
