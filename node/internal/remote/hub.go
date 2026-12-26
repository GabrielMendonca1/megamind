package remote

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// NewBearer returns a §1 device bearer and its credential_hash.
func NewBearer() (bearer, hash string) {
	bearer = random()
	return bearer, CredentialHash(bearer)
}

// CredentialHash is lowercase hex SHA-256 of the ASCII bearer.
func CredentialHash(bearer string) string {
	sum := sha256.Sum256([]byte(bearer))
	return hex.EncodeToString(sum[:])
}

// Hub calls one company hub with a device bearer.
type Hub struct {
	HTTP *http.Client
}

// ErrRevokeUnconfirmed means the hub refused self-revoke but the bearer
// still works (or could not be checked); the revocation stays pending.
var ErrRevokeUnconfirmed = errors.New("hub did not confirm the device revocation")

// SelfRevoke revokes the device that owns bearer (contract §6). The hub
// answers 200 {"revoked":true} also for an already revoked device, and 401
// only for an unknown bearer. A 401 is final only when the bearer is also
// refused by GET /me/device-prefs; this guards against hubs older than the
// route.
func (h *Hub) SelfRevoke(ctx context.Context, c Company, bearer string) error {
	var out struct {
		Revoked bool `json:"revoked"`
	}
	err := do(ctx, h.HTTP, request{method: http.MethodPost, url: c.API() + "/devices/self/revoke", bearer: bearer, out: &out})
	if HTTPStatus(err) == http.StatusUnauthorized {
		// 401 must mean the bearer is unknown. A hub older than the route
		// also answers 401 (its /devices/{id}/revoke wants a browser login),
		// so confirm that the bearer is really dead before giving up on it.
		probe := do(ctx, h.HTTP, request{url: c.API() + "/me/device-prefs", bearer: bearer})
		if probe == nil || !Denied(probe) {
			return ErrRevokeUnconfirmed
		}
		return nil
	}
	if err == nil && !out.Revoked {
		err = errors.New("hub did not confirm the revocation")
	}
	return err
}

// Rotate replaces the bearer; the device and its expiry stay. Repeating the
// call with the old bearer inside the hub's grace window returns the same
// credential, so a lost response is recoverable.
func (h *Hub) Rotate(ctx context.Context, c Company, bearer string) (string, error) {
	var out struct {
		Credential string `json:"credential"`
		DeviceID   string `json:"device_id"`
	}
	err := do(ctx, h.HTTP, request{method: http.MethodPost, url: c.API() + "/devices/rotate", bearer: bearer, out: &out})
	if err == nil && out.Credential == "" {
		err = errors.New("invalid rotation response")
	}
	return out.Credential, err
}

// Prefs is §7: the only per-device data the hub stores. No paths.
type Prefs struct {
	AutoOpen string `json:"auto_open"`
	HomeSet  bool   `json:"home_set"`
	OS       string `json:"os"`
	Label    string `json:"label,omitempty"`
}

// PutPrefs writes the device prefs.
func (h *Hub) PutPrefs(ctx context.Context, c Company, bearer string, p Prefs) error {
	return do(ctx, h.HTTP, request{method: http.MethodPut, url: c.API() + "/me/device-prefs", bearer: bearer, json: p})
}

// ToolError is an MCP tool failure with its Megamind code.
type ToolError struct {
	Code     string
	Result   json.RawMessage
	RPCError json.RawMessage
}

func (e *ToolError) Error() string { return "Megamind tool failed: " + e.Code }

// CallTool runs one MCP tools/call on the company endpoint.
func (h *Hub) CallTool(ctx context.Context, c Company, bearer, name string, args map[string]any) (map[string]any, error) {
	return h.callTool(ctx, c, bearer, nil, name, args, false)
}

// CallToolAs runs one tools/call as the session (in _meta, never an argument).
func (h *Hub) CallToolAs(ctx context.Context, c Company, bearer, session, name string, args map[string]any) (map[string]any, error) {
	return h.callTool(ctx, c, bearer, map[string]any{SessionMeta: session}, name, args, false)
}

// CallGuardedTool attests a v7 runtime registered through mm's local guard.
func (h *Hub) CallGuardedTool(ctx context.Context, c Company, bearer, name string, args map[string]any) (map[string]any, error) {
	return h.callTool(ctx, c, bearer, nil, name, args, true)
}

// TaskEnd is how the task of a session ended, as the mm of its computer saw
// it. It goes in _meta: a model never writes it.
type TaskEnd struct {
	EndedBy     string `json:"ended_by,omitempty"`
	Seq         int    `json:"seq"` // the same when sent again
	Interrupted bool   `json:"interrupted,omitempty"`
	Excerpt     bool   `json:"excerpt,omitempty"`
	Stopped     bool   `json:"stopped,omitempty"` // by the session that opened it
}

// ReportTask answers a task of the company as the session that has it.
func (h *Hub) ReportTask(ctx context.Context, c Company, bearer, session, id, status, text string, end TaskEnd) error {
	args := map[string]any{"id": id, "status": status}
	if text != "" {
		args["result"] = text
	}
	_, err := h.callTool(ctx, c, bearer, map[string]any{SessionMeta: session, "megamind/task": end}, "reply_request", args, false)
	return err
}

// SessionMeta is the _meta key of the caller's session on a hub tools/call.
const SessionMeta = "megamind/session_id"

func (h *Hub) callTool(ctx context.Context, c Company, bearer string, meta map[string]any, name string, args map[string]any, guarded bool) (map[string]any, error) {
	var rpc struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	params := map[string]any{"name": name, "arguments": args}
	if meta != nil {
		params["_meta"] = meta
	}
	err := do(ctx, h.HTTP, request{method: http.MethodPost, url: c.MCPURL, bearer: bearer, out: &rpc, guarded: guarded, full: true,
		json: map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params}})
	if err != nil {
		return nil, err
	}
	if bearer != "" && (bytes.Contains(rpc.Result, []byte(bearer)) || bytes.Contains(rpc.Error, []byte(bearer))) {
		return nil, &ToolError{Code: "invalid_hub_response"}
	}
	if len(rpc.Error) > 0 && string(rpc.Error) != "null" {
		return nil, &ToolError{Code: "rpc_error", RPCError: rpc.Error}
	}
	if len(rpc.Result) == 0 || string(rpc.Result) == "null" {
		return nil, &ToolError{Code: "rpc_error"}
	}
	raw, failed, err := ToolPayload(rpc.Result)
	if err != nil {
		return nil, &ToolError{Code: "rpc_error"}
	}
	var payload map[string]any
	_ = json.Unmarshal(raw, &payload)
	if failed {
		code := "tool_error"
		if e, ok := payload["error"].(map[string]any); ok {
			if s, ok := e["code"].(string); ok {
				code = s
			}
		}
		return nil, &ToolError{Code: code, Result: rpc.Result}
	}
	if payload == nil {
		payload = map[string]any{}
	}
	return payload, nil
}

// ToolPayload returns the structuredContent of a tool result, or the JSON in
// its first text item, and whether the tool failed.
func ToolPayload(result json.RawMessage) (payload []byte, failed bool, err error) {
	var r struct {
		IsError    bool            `json:"isError"`
		Structured json.RawMessage `json:"structuredContent"`
		Content    []struct{ Text string }
	}
	if err := json.Unmarshal(result, &r); err != nil {
		return nil, false, err
	}
	if len(r.Structured) > 0 && string(r.Structured) != "null" {
		return r.Structured, r.IsError, nil
	}
	for _, c := range r.Content {
		if c.Text != "" {
			return []byte(c.Text), r.IsError, nil
		}
	}
	return nil, r.IsError, nil
}

// Project is one visible catalog entry.
type Project struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Repos    []string `json:"repos"`
	Source   string   `json:"source,omitempty"`
	RepoKeys []string `json:"repo_keys,omitempty"`
}

// Projects reads list_projects (one page with every visible project) and
// drops hidden projects.
func (h *Hub) Projects(ctx context.Context, c Company, bearer string) ([]Project, error) {
	page, err := h.CallTool(ctx, c, bearer, "list_projects", map[string]any{})
	if err != nil {
		return nil, err
	}
	projects := []Project{}
	items, _ := page["items"].([]any)
	for _, raw := range items {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["id"].(string)
		if !ProjectID.MatchString(id) || m["hidden"] == true {
			continue
		}
		p := Project{ID: id, Repos: []string{}}
		p.Title, _ = m["title"].(string)
		p.Source, _ = m["source"].(string)
		if keys, ok := m["repo_keys"].([]any); ok {
			p.RepoKeys = []string{}
			for _, key := range keys {
				if s, ok := key.(string); ok {
					p.RepoKeys = append(p.RepoKeys, s)
				}
			}
		}
		if repos, ok := m["repos"].([]any); ok {
			for _, r := range repos {
				if s, ok := r.(string); ok && s != "" {
					p.Repos = append(p.Repos, s)
				}
			}
		}
		projects = append(projects, p)
	}
	return projects, nil
}

// Command is one GET /device/commands item.
type Command struct {
	ID        string          `json:"id"`
	Kind      string          `json:"kind"`
	Args      json.RawMessage `json:"args"`
	Status    string          `json:"status"`
	ExpiresAt string          `json:"expires_at"`
	// OwnerInput: the server attests that the owner themselves opened this
	// session, through their own signed-in agent. An older server never does.
	OwnerInput *OwnerInput `json:"owner_input"`
	// Task is the id of the task the prompt gives; mm answers it
	// (engine/session_results.go). An older server sends none.
	Task string `json:"task_id"`
}

// OwnerInput is the account that spoke, and its name in the company.
type OwnerInput struct {
	Account string `json:"account"`
	Name    string `json:"name"`
}

// Commands claims the queued commands of this device (they become running).
func (h *Hub) Commands(ctx context.Context, c Company, bearer string) ([]Command, error) {
	var out struct {
		Items []Command `json:"items"`
	}
	err := do(ctx, h.HTTP, request{url: c.API() + "/device/commands", bearer: bearer, out: &out})
	return out.Items, err
}

// Result is a command outcome.
type Result struct {
	OK       bool            `json:"ok"`
	Terminal string          `json:"terminal_handle,omitempty"`
	Code     string          `json:"error_code,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"` // local App answers with a payload (personal_spaces); never sent to a hub
}

// CommandResult reports the outcome of a running command.
func (h *Hub) CommandResult(ctx context.Context, c Company, bearer, id string, r Result) error {
	r.Data = nil
	return do(ctx, h.HTTP, request{method: http.MethodPost, url: c.API() + "/device/commands/" + id + "/result", bearer: bearer, json: r})
}

// Event is one SSE frame from the company events stream.
type Event struct {
	Kind string
	Data string
}

// EventsIdle is how long a stream may stay silent; the hub sends a keepalive
// every 25 s.
const EventsIdle = 60 * time.Second

// Events reads the company SSE stream until it ends, ctx is done or the
// stream is idle for EventsIdle. connected is called once the hub accepts
// the stream. The error is a *StatusError when the hub refused it.
func (h *Hub) Events(ctx context.Context, c Company, bearer string, connected func(), on func(Event)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.EventsURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Megamind-Person-API", "1")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+bearer)
	sendVersion(req)
	resp, err := h.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	readMinVersion(resp)
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return statusError(req, resp.StatusCode, raw)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return fmt.Errorf("events stream has content type %q", resp.Header.Get("Content-Type"))
	}
	connected()
	idle := time.AfterFunc(EventsIdle, cancel)
	defer idle.Stop()
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	var ev Event
	for scanner.Scan() {
		idle.Reset(EventsIdle)
		line := scanner.Text()
		switch {
		case line == "":
			if ev.Kind != "" || ev.Data != "" {
				if ev.Kind == "" {
					ev.Kind = "message"
				}
				on(ev)
			}
			ev = Event{}
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			ev.Kind = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
			if ev.Data != "" {
				ev.Data += "\n"
			}
			ev.Data += data
		}
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	if ctx.Err() != nil && ctx.Err() != context.Canceled {
		return ctx.Err()
	}
	return errors.New("events stream closed")
}

// Ops is the member-visible manual and machine labels from GET /ops.
func (h *Hub) Ops(ctx context.Context, c Company, bearer string) (OpsView, error) {
	var out OpsView
	err := do(ctx, h.HTTP, request{method: http.MethodGet, url: c.API() + "/ops", bearer: bearer, out: &out})
	return out, err
}

type OpsView struct {
	Manual string `json:"manual"`
	VMs    []struct {
		Label string `json:"label"`
	} `json:"vms"`
}
