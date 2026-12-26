package engine

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"megamind/node/internal/fsx"
	"megamind/node/internal/mcp"
	"megamind/node/internal/remote"
)

const defaultOutboxHold = 30 * time.Second

// outboxRestoreDelay is the minimum wait before auto-sending a draft restored
// at start, so the daemon can sync its account and companies first.
const outboxRestoreDelay = 5 * time.Second

// ErrOutboxNotFound is returned when an outbox draft id does not exist.
var ErrOutboxNotFound = errors.New("outbox item not found")

// OutboxItem is one held cross-person agent reply waiting to be sent.
type OutboxItem struct {
	ID        string     `json:"id"`
	Company   string     `json:"company"`
	RequestID string     `json:"request_id"`
	Title     string     `json:"title"`
	ToName    string     `json:"to_name"`
	Status    string     `json:"status"`
	Result    string     `json:"result"`
	SendAt    *time.Time `json:"send_at"`
	CreatedAt time.Time  `json:"created_at"`
}

// OutboxView is GET /v1/outbox.
type OutboxView struct {
	Auto        bool         `json:"auto"`
	HoldSeconds int          `json:"hold_seconds"`
	Items       []OutboxItem `json:"items"`
}

// OutboxSettingsView is PUT /v1/outbox/settings.
type OutboxSettingsView struct {
	Auto        bool `json:"auto"`
	HoldSeconds int  `json:"hold_seconds"`
}

// outboxEntry is one held draft. Its exported fields are on disk (outbox.json,
// mode 0600), so held replies survive an mm restart or crash.
type outboxEntry struct {
	Item    OutboxItem     `json:"item"`
	Account string         `json:"account"`
	Server  string         `json:"server"` // of the company: another server's company may get its name
	Call    mcp.CallParams `json:"call"`
	timer   Timer
	sending bool
}

// stop ends the countdown.
func (entry *outboxEntry) stop() {
	if entry.timer != nil {
		entry.timer.Stop()
		entry.timer = nil
	}
}

type outboxStore struct {
	mu    sync.Mutex
	items map[string]*outboxEntry
}

func (e *Engine) outboxHoldDuration() time.Duration {
	if e.opt.OutboxHold > 0 {
		return e.opt.OutboxHold
	}
	return defaultOutboxHold
}

// countDown schedules the auto-send of a draft after d.
func (e *Engine) countDown(entry *outboxEntry, d time.Duration) {
	send := func() { e.autoSendOutbox(entry.Item.ID) }
	if e.opt.OutboxTimer != nil {
		entry.timer = e.opt.OutboxTimer(d, send)
	} else {
		entry.timer = time.AfterFunc(d, send)
	}
}

func (e *Engine) outboxChanged(company string) {
	e.Bus.Publish("outbox", map[string]string{"company": company})
}

func (e *Engine) outboxHoldSeconds() int { return max(1, int(e.outboxHoldDuration()/time.Second)) }

func (e *Engine) outboxAutoEnabled() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.st.OutboxAuto == nil {
		return true
	}
	return *e.st.OutboxAuto
}

func (e *Engine) outboxOwnerLabel(account string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if a := e.st.Accounts[account]; a != nil {
		if name := strings.TrimSpace(a.Identity.Name); name != "" {
			return name
		}
		if email := strings.TrimSpace(a.Identity.Email); email != "" {
			if before, _, ok := strings.Cut(email, "@"); ok && before != "" {
				return before
			}
			return email
		}
	}
	return "the user"
}

// Outbox returns the current auto-reply setting and queued drafts.
func (e *Engine) Outbox() OutboxView { return e.outboxFor("") }

// AccountOutbox scopes the desktop API to the caller's current identity. Older
// clients without an account header still use the machine-level Outbox.
func (e *Engine) AccountOutbox(account string) (OutboxView, error) {
	if err := e.checkWriteAccountLocked(account); err != nil {
		return OutboxView{}, err
	}
	return e.outboxFor(account), nil
}

func (e *Engine) outboxFor(account string) OutboxView {
	auto := e.outboxAutoEnabled()
	e.outbox.mu.Lock()
	items := make([]OutboxItem, 0, len(e.outbox.items))
	for _, entry := range e.outbox.items {
		if entry.sending || (account != "" && entry.Account != account) {
			continue
		}
		items = append(items, entry.Item)
	}
	e.outbox.mu.Unlock()
	sort.Slice(items, func(i, j int) bool {
		if !items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].CreatedAt.Before(items[j].CreatedAt)
		}
		return items[i].ID < items[j].ID
	})
	return OutboxView{
		Auto:        auto,
		HoldSeconds: e.outboxHoldSeconds(),
		Items:       items,
	}
}

// SetOutboxAuto updates and persists whether cross-person replies auto-send.
// Turning auto off cancels active countdowns so nothing leaves automatically.
func (e *Engine) SetOutboxAuto(auto bool) (OutboxSettingsView, error) {
	e.mu.Lock()
	e.st.OutboxAuto = &auto
	err := saveState(e.opt.Layout.StateFile(), e.st)
	e.mu.Unlock()
	if err != nil {
		return OutboxSettingsView{}, err
	}
	companies := map[string]bool{}
	if !auto {
		e.outbox.mu.Lock()
		for _, entry := range e.outbox.items {
			entry.stop()
			if entry.Item.SendAt != nil {
				entry.Item.SendAt = nil
				companies[entry.Item.Company] = true
			}
		}
		e.saveOutboxLocked()
		e.outbox.mu.Unlock()
	}
	if len(companies) == 0 {
		companies[""] = true
	}
	for company := range companies {
		e.outboxChanged(company)
	}
	return OutboxSettingsView{Auto: auto, HoldSeconds: e.outboxHoldSeconds()}, nil
}

// takeOutbox stops the countdown of a draft, changes it and saves. A draft
// being sent is not there any more.
func (e *Engine) takeOutbox(id string, change func(*outboxEntry)) (*outboxEntry, error) {
	e.outbox.mu.Lock()
	defer e.outbox.mu.Unlock()
	entry := e.outbox.items[id]
	if entry == nil || entry.sending {
		return nil, ErrOutboxNotFound
	}
	entry.stop()
	change(entry)
	e.saveOutboxLocked()
	taken := *entry
	return &taken, nil
}

// HoldOutbox stops the auto-send countdown for an item; it remains a draft until
// explicitly sent or discarded.
func (e *Engine) HoldOutbox(id string) (OutboxItem, error) {
	entry, err := e.takeOutbox(id, func(entry *outboxEntry) { entry.Item.SendAt = nil })
	if err != nil {
		return OutboxItem{}, err
	}
	e.outboxChanged(entry.Item.Company)
	return entry.Item, nil
}

// DiscardOutbox drops a held draft without sending anything to the hub.
func (e *Engine) DiscardOutbox(id string) error {
	entry, err := e.takeOutbox(id, func(*outboxEntry) { delete(e.outbox.items, id) })
	if err == nil {
		e.outboxChanged(entry.Item.Company)
	}
	return err
}

// SendOutbox flushes a held draft to the hub immediately, optionally replacing
// its result text, and returns the hub's reply payload.
func (e *Engine) SendOutbox(ctx context.Context, id string, editedResult *string) (json.RawMessage, error) {
	entry, err := e.takeOutbox(id, func(entry *outboxEntry) {
		entry.sending = true
		if editedResult != nil {
			entry.Item.Result = *editedResult
			args := map[string]json.RawMessage{}
			maps.Copy(args, entry.Call.Arguments)
			args["result"] = jsonString(*editedResult)
			entry.Call.Arguments = args
		}
	})
	if err != nil {
		return nil, err
	}
	reply, err := e.flushOutboxEntry(ctx, entry)
	e.outbox.mu.Lock()
	if err == nil {
		delete(e.outbox.items, id)
	} else if held := e.outbox.items[id]; held != nil {
		// Keep the draft safely held so the user never loses their text on a
		// transient hub failure.
		held.sending, held.Item.SendAt = false, nil
	}
	e.saveOutboxLocked()
	e.outbox.mu.Unlock()
	e.outboxChanged(entry.Item.Company)
	return reply, err
}

func (e *Engine) autoSendOutbox(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := e.SendOutbox(ctx, id, nil); err != nil && !errors.Is(err, ErrOutboxNotFound) {
		e.opt.Logf("mm: outbox auto-send %s failed: %v", id, err)
	}
}

// maybeHoldOutbox intercepts final replies (`done` / `failed` with non-empty
// result) to requests coming from another person (`from_owner != me`) and holds
// them in mm's local outbox instead of sending them immediately to the hub.
func (e *Engine) maybeHoldOutbox(ctx context.Context, slug string, lease *HubProxy, p mcp.CallParams) (mcp.Reply, bool) {
	reqID, status, result, ok := parseOutboxCandidate(p)
	if !ok {
		return mcp.Reply{}, false
	}

	myUser := e.deviceUser(lease.account, slug)
	if myUser == "" {
		return mcp.Reply{}, false
	}
	req, found := e.lookupOpenHubRequest(ctx, lease, reqID)
	if !found {
		return mcp.Reply{}, false
	}
	owner := cmp.Or(strings.TrimSpace(req.FromOwner), strings.TrimSpace(req.FromOwnerID))
	// Requests from yourself (your own account or your own agents) never enter
	// the outbox.
	if owner == "" || owner == myUser {
		return mcp.Reply{}, false
	}

	now := e.opt.Now().UTC()
	auto, hold := e.outboxAutoEnabled(), e.outboxHoldDuration()
	requestID := cmp.Or(req.ID, reqID)

	e.outbox.mu.Lock()
	var entry *outboxEntry
	for _, cur := range e.outbox.items {
		if !cur.sending && cur.Account == lease.account && cur.Item.Company == slug && cur.Item.RequestID == requestID {
			entry = cur
			break
		}
	}
	if entry == nil {
		entry = &outboxEntry{Item: OutboxItem{ID: "out_" + randomHex(8), Company: slug, RequestID: requestID, CreatedAt: now}, Account: lease.account, Server: lease.Company.Origin()}
		e.outbox.items[entry.Item.ID] = entry
	}
	entry.stop()
	entry.Call = p
	item := &entry.Item
	item.Title, item.ToName, item.Status, item.Result, item.SendAt = req.Title, cmp.Or(strings.TrimSpace(req.FromOwnerName), owner), status, result, nil
	if auto {
		at := now.Add(hold)
		item.SendAt = &at
		e.countDown(entry, hold)
	}
	held := *item
	e.saveOutboxLocked()
	e.outbox.mu.Unlock()
	e.outboxChanged(slug)

	person := e.outboxOwnerLabel(lease.account)
	secs := e.outboxHoldSeconds()
	msg := fmt.Sprintf("held: sends in %d s unless %s stops it", secs, person)
	if !auto {
		msg = fmt.Sprintf("held: waiting for %s to send (auto-reply is off)", person)
	}
	structured := map[string]any{
		"held":         true,
		"outbox_id":    held.ID,
		"request_id":   held.RequestID,
		"status":       held.Status,
		"send_at":      held.SendAt,
		"hold_seconds": secs,
	}
	resBytes, _ := json.Marshal(map[string]any{
		"content":           []map[string]string{{"type": "text", "text": msg}},
		"structuredContent": structured,
	})
	return mcp.Reply{Result: resBytes}, true
}

func parseOutboxCandidate(p mcp.CallParams) (reqID, status, result string, ok bool) {
	if p.Name != "reply_request" {
		return "", "", "", false
	}
	status = jsonStringArg(p.Arguments, "status")
	if status != "done" && status != "failed" {
		return "", "", "", false
	}
	result = jsonStringArg(p.Arguments, "result")
	if strings.TrimSpace(result) == "" {
		return "", "", "", false
	}
	reqID = jsonStringArg(p.Arguments, "id")
	if reqID == "" {
		return "", "", "", false
	}
	return reqID, status, result, true
}

func jsonStringArg(args map[string]json.RawMessage, key string) (s string) {
	_ = json.Unmarshal(args[key], &s)
	return s
}

func (e *Engine) deviceUser(account, slug string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if a := e.st.Accounts[account]; a != nil {
		if d := a.Devices[slug]; d != nil {
			return d.User
		}
	}
	return ""
}

type hubInboxRequest struct {
	ID            string `json:"id"`
	RequestID     string `json:"request_id"`
	Title         string `json:"title"`
	FromOwner     string `json:"from_owner"`
	FromOwnerID   string `json:"from_owner_id"`
	FromOwnerName string `json:"from_owner_name"`
}

func (e *Engine) lookupOpenHubRequest(ctx context.Context, lease *HubProxy, id string) (hubInboxRequest, bool) {
	apiBase := lease.Company.API()
	if apiBase == "" {
		return hubInboxRequest{}, false
	}
	status, raw, err := lease.request(ctx, http.MethodGet, apiBase+"/me/requests?box=inbox&status=open&limit=100", nil)
	if err != nil || status != http.StatusOK {
		return hubInboxRequest{}, false
	}
	var doc struct {
		Items []hubInboxRequest `json:"items"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return hubInboxRequest{}, false
	}
	for _, item := range doc.Items {
		if item.ID == id || (item.RequestID != "" && item.RequestID == id) {
			return item, true
		}
	}
	return hubInboxRequest{}, false
}

// request sends JSON to the company's server as this device and reads the
// answer, up to 1 MiB.
func (p *HubProxy) request(ctx context.Context, method, address string, body any) (int, []byte, error) {
	var in io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		in = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, address, in)
	if err != nil {
		return 0, nil, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, err
}

// OutboxHubError is a hub refusal of a held reply (MCP tool error or non-2xx
// person route). The draft stays held so the reply is never lost silently.
type OutboxHubError struct {
	Code    string   `json:"code"`
	Message string   `json:"message"`
	Allowed []string `json:"allowed,omitempty"`
}

func (e *OutboxHubError) Error() string {
	if e.Message != "" {
		return "hub refused the reply: " + e.Message
	}
	return "hub refused the reply: " + e.Code
}

// refusalIn reads the error of a hub's answer, or nil.
func refusalIn(answer []byte) *OutboxHubError {
	var doc struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(answer, &doc) != nil || len(doc.Error) == 0 || string(doc.Error) == "null" {
		return nil
	}
	var refused struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Detail  struct {
			Allowed []string `json:"allowed"`
		} `json:"detail"`
	}
	if json.Unmarshal(doc.Error, &refused) != nil {
		var code string
		_ = json.Unmarshal(doc.Error, &code)
		return &OutboxHubError{Code: code}
	}
	return &OutboxHubError{Code: refused.Code, Message: refused.Message, Allowed: refused.Detail.Allowed}
}

func (e *Engine) flushOutboxEntry(ctx context.Context, entry *outboxEntry) (json.RawMessage, error) {
	// Prefer replaying the original MCP tool call while the originating agent
	// session is still live so session provenance is preserved.
	lease, err := e.mcpLease(ctx, entry.Item.Company, "tools/call", entry.Call)
	if err == nil {
		defer lease.Close()
		reply, err := e.callLeased(lease, "tools/call", entry.Call)
		if err != nil {
			return nil, err
		}
		if len(reply.Error) > 0 {
			return nil, fmt.Errorf("hub rpc error: %s", string(reply.Error))
		}
		payload, failed, _ := remote.ToolPayload(reply.Result)
		if refused := refusalIn(payload); refused != nil {
			return nil, refused
		}
		if failed {
			return nil, &OutboxHubError{Code: "tool_error", Message: string(payload)}
		}
		if !json.Valid(payload) {
			payload = reply.Result
		}
		return payload, nil
	}
	if !errors.Is(err, mcp.ErrSessionClosed) {
		return nil, err
	}

	// If the local agent session already exited, send via the user's enrolled
	// device on POST /me/requests/{id}/reply so auto-reply still succeeds.
	lease, err = e.OpenHubProxy(ctx, entry.Account, entry.Item.Company)
	if err != nil {
		return nil, err
	}
	defer lease.Close()
	if lease.Company.Origin() != entry.Server {
		return nil, fmt.Errorf("this answer is for %s of %s, not of %s", entry.Item.Company, entry.Server, lease.Company.Origin())
	}
	body := map[string]string{"status": entry.Item.Status}
	if entry.Item.Result != "" {
		body["result"] = entry.Item.Result
	}
	status, raw, err := lease.request(ctx, http.MethodPost, lease.Company.API()+"/me/requests/"+url.PathEscape(entry.Item.RequestID)+"/reply", body)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		if refused := refusalIn(raw); refused != nil {
			return nil, refused
		}
		return nil, &OutboxHubError{Code: fmt.Sprintf("http_%d", status), Message: strings.TrimSpace(string(raw))}
	}
	if len(raw) == 0 {
		return json.RawMessage(`{"ok":true}`), nil
	}
	return raw, nil
}

// stopOutboxTimers cancels pending auto-send timers during daemon shutdown.
func (e *Engine) stopOutboxTimers() {
	e.outbox.mu.Lock()
	for _, entry := range e.outbox.items {
		entry.stop()
	}
	e.outbox.mu.Unlock()
}

func (e *Engine) outboxFile() string { return filepath.Join(e.opt.Layout.State, "outbox.json") }

// saveOutboxLocked writes the queue; e.outbox.mu must be held.
func (e *Engine) saveOutboxLocked() {
	items := []*outboxEntry{}
	for _, id := range sortedKeys(e.outbox.items) {
		items = append(items, e.outbox.items[id])
	}
	data, err := json.MarshalIndent(items, "", "  ")
	if err == nil {
		err = fsx.WriteFile(e.outboxFile(), data)
	}
	if err != nil {
		e.opt.Logf("mm: could not save outbox: %v", err)
	}
}

// restoreOutbox reloads held drafts and re-arms countdowns. A draft whose
// send time passed while mm was down is sent shortly after start, once the
// daemon had a moment to sync.
func (e *Engine) restoreOutbox() {
	data, err := os.ReadFile(e.outboxFile())
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			e.opt.Logf("mm: could not read outbox: %v", err)
		}
		return
	}
	var items []*outboxEntry
	if err := json.Unmarshal(data, &items); err != nil {
		e.opt.Logf("mm: could not parse outbox: %v", err)
		return
	}
	auto := e.outboxAutoEnabled()
	now := e.opt.Now()
	companies := map[string]bool{}
	e.outbox.mu.Lock()
	for _, entry := range items {
		if entry == nil || entry.Item.ID == "" || e.outbox.items[entry.Item.ID] != nil {
			continue
		}
		if entry.Server == "" { // written by mm 0.5.0
			entry.Server = e.companyServer(entry.Account, entry.Item.Company)
		}
		if !auto {
			entry.Item.SendAt = nil
		}
		if entry.Item.SendAt != nil {
			wait := max(entry.Item.SendAt.Sub(now), outboxRestoreDelay)
			at := now.Add(wait).UTC()
			entry.Item.SendAt = &at
			e.countDown(entry, wait)
		}
		e.outbox.items[entry.Item.ID] = entry
		companies[entry.Item.Company] = true
	}
	e.saveOutboxLocked()
	e.outbox.mu.Unlock()
	for company := range companies {
		e.outboxChanged(company)
	}
}
