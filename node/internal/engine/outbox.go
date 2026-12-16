package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"megamind/node/internal/fsx"
	"megamind/node/internal/mcp"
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

type outboxEntry struct {
	item    OutboxItem
	account string
	call    mcp.CallParams
	timer   *time.Timer
	sending bool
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

func (e *Engine) outboxHoldSeconds() int {
	d := e.outboxHoldDuration()
	secs := int(d / time.Second)
	if secs <= 0 {
		return 1
	}
	return secs
}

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

func newOutboxID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "out_" + hex.EncodeToString(b[:])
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
		if entry.sending || (account != "" && entry.account != account) {
			continue
		}
		items = append(items, cloneOutboxItem(entry.item))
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

func cloneOutboxItem(in OutboxItem) OutboxItem {
	out := in
	if in.SendAt != nil {
		t := *in.SendAt
		out.SendAt = &t
	}
	return out
}

// SetOutboxAuto updates and persists whether cross-person replies auto-send.
// Turning auto off cancels active countdowns so nothing leaves automatically.
func (e *Engine) SetOutboxAuto(auto bool) (OutboxSettingsView, error) {
	e.mu.Lock()
	val := auto
	e.st.OutboxAuto = &val
	err := saveState(e.opt.Layout.StateFile(), e.st)
	e.mu.Unlock()
	if err != nil {
		return OutboxSettingsView{}, err
	}
	companies := map[string]struct{}{}
	if !auto {
		e.outbox.mu.Lock()
		for _, entry := range e.outbox.items {
			if entry.timer != nil {
				entry.timer.Stop()
				entry.timer = nil
			}
			if entry.item.SendAt != nil {
				entry.item.SendAt = nil
				companies[entry.item.Company] = struct{}{}
			}
		}
		e.saveOutboxLocked()
		e.outbox.mu.Unlock()
	}
	if len(companies) == 0 {
		e.Bus.Publish("outbox", map[string]string{"company": ""})
	} else {
		for company := range companies {
			e.Bus.Publish("outbox", map[string]string{"company": company})
		}
	}
	return OutboxSettingsView{Auto: auto, HoldSeconds: e.outboxHoldSeconds()}, nil
}

// HoldOutbox stops the auto-send countdown for an item; it remains a draft until
// explicitly sent or discarded.
func (e *Engine) HoldOutbox(id string) (OutboxItem, error) {
	e.outbox.mu.Lock()
	entry := e.outbox.items[id]
	if entry == nil || entry.sending {
		e.outbox.mu.Unlock()
		return OutboxItem{}, ErrOutboxNotFound
	}
	if entry.timer != nil {
		entry.timer.Stop()
		entry.timer = nil
	}
	entry.item.SendAt = nil
	out := cloneOutboxItem(entry.item)
	company := entry.item.Company
	e.saveOutboxLocked()
	e.outbox.mu.Unlock()
	e.Bus.Publish("outbox", map[string]string{"company": company})
	return out, nil
}

// DiscardOutbox drops a held draft without sending anything to the hub.
func (e *Engine) DiscardOutbox(id string) error {
	e.outbox.mu.Lock()
	entry := e.outbox.items[id]
	if entry == nil || entry.sending {
		e.outbox.mu.Unlock()
		return ErrOutboxNotFound
	}
	if entry.timer != nil {
		entry.timer.Stop()
		entry.timer = nil
	}
	company := entry.item.Company
	delete(e.outbox.items, id)
	e.saveOutboxLocked()
	e.outbox.mu.Unlock()
	e.Bus.Publish("outbox", map[string]string{"company": company})
	return nil
}

// SendOutbox flushes a held draft to the hub immediately, optionally replacing
// its result text, and returns the hub's reply payload.
func (e *Engine) SendOutbox(ctx context.Context, id string, editedResult *string) (json.RawMessage, error) {
	e.outbox.mu.Lock()
	entry := e.outbox.items[id]
	if entry == nil || entry.sending {
		e.outbox.mu.Unlock()
		return nil, ErrOutboxNotFound
	}
	if entry.timer != nil {
		entry.timer.Stop()
		entry.timer = nil
	}
	entry.sending = true
	if editedResult != nil {
		entry.item.Result = *editedResult
		if entry.call.Arguments == nil {
			entry.call.Arguments = map[string]json.RawMessage{}
		}
		if raw, err := json.Marshal(*editedResult); err == nil {
			entry.call.Arguments["result"] = raw
		}
	}
	e.saveOutboxLocked()
	snapshot := outboxEntry{
		item:    cloneOutboxItem(entry.item),
		account: entry.account,
		call:    cloneCallParams(entry.call),
	}
	e.outbox.mu.Unlock()

	reply, err := e.flushOutboxEntry(ctx, snapshot)
	if err != nil {
		// Keep the draft safely held so the user never loses their text on a
		// transient hub failure.
		e.outbox.mu.Lock()
		if cur := e.outbox.items[id]; cur == entry {
			cur.sending = false
			cur.item.SendAt = nil
		}
		e.saveOutboxLocked()
		e.outbox.mu.Unlock()
		e.Bus.Publish("outbox", map[string]string{"company": snapshot.item.Company})
		return nil, err
	}

	e.outbox.mu.Lock()
	delete(e.outbox.items, id)
	e.saveOutboxLocked()
	e.outbox.mu.Unlock()
	e.Bus.Publish("outbox", map[string]string{"company": snapshot.item.Company})
	return reply, nil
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
	fromOwner := strings.TrimSpace(req.FromOwner)
	if fromOwner == "" {
		fromOwner = strings.TrimSpace(req.FromOwnerID)
	}
	// Requests from yourself (your own account or your own agents) never enter
	// the outbox.
	if fromOwner == "" || fromOwner == myUser {
		return mcp.Reply{}, false
	}

	toName := strings.TrimSpace(req.FromOwnerName)
	if toName == "" {
		toName = fromOwner
	}
	canonicalReqID := req.ID
	if canonicalReqID == "" {
		canonicalReqID = reqID
	}

	now := e.opt.Now().UTC()
	auto := e.outboxAutoEnabled()
	hold := e.outboxHoldDuration()
	var sendAt *time.Time
	if auto {
		t := now.Add(hold)
		sendAt = &t
	}

	callCopy := cloneCallParams(p)
	var item OutboxItem

	e.outbox.mu.Lock()
	if e.outbox.items == nil {
		e.outbox.items = map[string]*outboxEntry{}
	}
	var existing *outboxEntry
	for _, cur := range e.outbox.items {
		if !cur.sending && cur.account == lease.account && cur.item.Company == slug && cur.item.RequestID == canonicalReqID {
			existing = cur
			break
		}
	}
	if existing != nil {
		if existing.timer != nil {
			existing.timer.Stop()
			existing.timer = nil
		}
		existing.item.Title = req.Title
		existing.item.ToName = toName
		existing.item.Status = status
		existing.item.Result = result
		existing.item.SendAt = sendAt
		existing.account = lease.account
		existing.call = callCopy
		if auto {
			id := existing.item.ID
			existing.timer = time.AfterFunc(hold, func() { e.autoSendOutbox(id) })
		}
		item = cloneOutboxItem(existing.item)
	} else {
		id := newOutboxID()
		entry := &outboxEntry{
			item: OutboxItem{
				ID:        id,
				Company:   slug,
				RequestID: canonicalReqID,
				Title:     req.Title,
				ToName:    toName,
				Status:    status,
				Result:    result,
				SendAt:    sendAt,
				CreatedAt: now,
			},
			account: lease.account,
			call:    callCopy,
		}
		if auto {
			entry.timer = time.AfterFunc(hold, func() { e.autoSendOutbox(id) })
		}
		e.outbox.items[id] = entry
		item = cloneOutboxItem(entry.item)
	}
	e.saveOutboxLocked()
	e.outbox.mu.Unlock()

	e.Bus.Publish("outbox", map[string]string{"company": slug})

	owner := e.outboxOwnerLabel(lease.account)
	secs := e.outboxHoldSeconds()
	msg := fmt.Sprintf("held: sends in %d s unless %s stops it", secs, owner)
	if !auto {
		msg = fmt.Sprintf("held: waiting for %s to send (auto-reply is off)", owner)
	}
	structured := map[string]any{
		"held":         true,
		"outbox_id":    item.ID,
		"request_id":   item.RequestID,
		"status":       item.Status,
		"send_at":      item.SendAt,
		"hold_seconds": secs,
	}
	resBytes, _ := json.Marshal(map[string]any{
		"content":           []map[string]string{{"type": "text", "text": msg}},
		"structuredContent": structured,
	})
	return mcp.Reply{Result: resBytes}, true
}

func parseOutboxCandidate(p mcp.CallParams) (reqID, status, result string, ok bool) {
	switch p.Name {
	case "reply":
	case "task":
		op := jsonStringArg(p.Arguments, "op")
		if op != "" && op != "reply" && op != "update" {
			return "", "", "", false
		}
	default:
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
		reqID = jsonStringArg(p.Arguments, "request_id")
	}
	if reqID == "" {
		return "", "", "", false
	}
	return reqID, status, result, true
}

func jsonStringArg(args map[string]json.RawMessage, key string) string {
	raw, ok := args[key]
	if !ok || len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func cloneCallParams(p mcp.CallParams) mcp.CallParams {
	out := mcp.CallParams{Name: p.Name, Meta: append(json.RawMessage(nil), p.Meta...)}
	if len(p.Arguments) > 0 {
		out.Arguments = make(map[string]json.RawMessage, len(p.Arguments))
		for k, v := range p.Arguments {
			cp := make(json.RawMessage, len(v))
			copy(cp, v)
			out.Arguments[k] = cp
		}
	}
	return out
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+"/me/requests?box=inbox&status=open&limit=100", nil)
	if err != nil {
		return hubInboxRequest{}, false
	}
	resp, err := lease.Do(req)
	if err != nil {
		return hubInboxRequest{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return hubInboxRequest{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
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

// toolError extracts a hub tool failure from an MCP tools/call result.
func toolError(raw json.RawMessage) *OutboxHubError {
	var env struct {
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		Content           []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return nil
	}
	parse := func(b []byte) *OutboxHubError {
		var doc struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(b, &doc) != nil || len(doc.Error) == 0 || string(doc.Error) == "null" {
			return nil
		}
		var detail struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Detail  struct {
				Allowed []string `json:"allowed"`
			} `json:"detail"`
		}
		if json.Unmarshal(doc.Error, &detail) != nil {
			var code string
			_ = json.Unmarshal(doc.Error, &code)
			return &OutboxHubError{Code: code}
		}
		return &OutboxHubError{Code: detail.Code, Message: detail.Message, Allowed: detail.Detail.Allowed}
	}
	if len(env.StructuredContent) > 0 {
		if he := parse(env.StructuredContent); he != nil {
			return he
		}
	}
	for _, c := range env.Content {
		if he := parse([]byte(c.Text)); he != nil {
			return he
		}
	}
	if env.IsError {
		msg := ""
		if len(env.Content) > 0 {
			msg = env.Content[0].Text
		}
		return &OutboxHubError{Code: "tool_error", Message: msg}
	}
	return nil
}

// acceptFirst reports whether a final status was refused only because the
// request was never accepted (sent -> done is not a valid transition).
func acceptFirst(he *OutboxHubError) bool {
	return he != nil && he.Code == "conflict" && slices.Contains(he.Allowed, "accepted")
}

func (e *Engine) flushOutboxEntry(ctx context.Context, entry outboxEntry) (json.RawMessage, error) {
	// Prefer replaying the original MCP tool call while the originating agent
	// session is still live so session provenance is preserved.
	if lease, err := e.mcpLease(ctx, entry.item.Company, "tools/call", entry.call); err == nil {
		defer lease.Close()
		call := func(p mcp.CallParams) (json.RawMessage, error) {
			reply, callErr := mcp.CallHub(lease.ctx, e.hub.HTTP, lease.Company.MCPURL, lease.bearer, "tools/call", lease.callParams(p))
			var status mcp.HubHTTPError
			if errors.As(callErr, &status) && (int(status) == http.StatusUnauthorized || int(status) == http.StatusForbidden) {
				e.hubDenied(lease.account, entry.item.Company, lease.bearer)
			}
			if callErr != nil {
				return nil, callErr
			}
			if len(reply.Error) > 0 {
				return nil, fmt.Errorf("hub rpc error: %s", string(reply.Error))
			}
			if he := toolError(reply.Result); he != nil {
				return nil, he
			}
			return unwrapMCPReply(reply.Result), nil
		}
		out, err := call(entry.call)
		var he *OutboxHubError
		if errors.As(err, &he) && acceptFirst(he) {
			accept := cloneCallParams(entry.call)
			accept.Arguments["status"] = json.RawMessage(`"accepted"`)
			delete(accept.Arguments, "result")
			if _, aerr := call(accept); aerr != nil {
				return nil, aerr
			}
			out, err = call(entry.call)
		}
		return out, err
	} else if !errors.Is(err, mcp.ErrSessionClosed) {
		return nil, err
	}

	// If the local agent session already exited, send via the user's enrolled
	// device on POST /me/requests/{id}/reply so auto-reply still succeeds.
	lease, err := e.OpenHubProxy(ctx, entry.account, entry.item.Company)
	if err != nil {
		return nil, err
	}
	defer lease.Close()
	post := func(status, result string) (json.RawMessage, error) {
		body := map[string]string{"status": status}
		if result != "" {
			body["result"] = result
		}
		payload, _ := json.Marshal(body)
		dest := lease.Company.API() + "/me/requests/" + url.PathEscape(entry.item.RequestID) + "/reply"
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, dest, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := lease.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if he := toolError(json.RawMessage(`{"content":[{"text":` + strconv.Quote(string(raw)) + `}]}`)); he != nil {
				return nil, he
			}
			return nil, &OutboxHubError{Code: fmt.Sprintf("http_%d", resp.StatusCode), Message: strings.TrimSpace(string(raw))}
		}
		if len(raw) == 0 {
			return json.RawMessage(`{"ok":true}`), nil
		}
		return json.RawMessage(raw), nil
	}
	out, err := post(entry.item.Status, entry.item.Result)
	var he *OutboxHubError
	if errors.As(err, &he) && acceptFirst(he) {
		if _, aerr := post("accepted", ""); aerr != nil {
			return nil, aerr
		}
		out, err = post(entry.item.Status, entry.item.Result)
	}
	return out, err
}

func unwrapMCPReply(raw json.RawMessage) json.RawMessage {
	var envelope struct {
		StructuredContent json.RawMessage `json:"structuredContent"`
		Content           []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &envelope) == nil {
		if len(envelope.StructuredContent) > 0 && string(envelope.StructuredContent) != "null" {
			return envelope.StructuredContent
		}
		if len(envelope.Content) > 0 && json.Valid([]byte(envelope.Content[0].Text)) {
			return json.RawMessage(envelope.Content[0].Text)
		}
	}
	if len(raw) > 0 {
		return raw
	}
	return json.RawMessage(`{"ok":true}`)
}

// stopOutboxTimers cancels pending auto-send timers during daemon shutdown.
func (e *Engine) stopOutboxTimers() {
	e.outbox.mu.Lock()
	for _, entry := range e.outbox.items {
		if entry.timer != nil {
			entry.timer.Stop()
			entry.timer = nil
		}
	}
	e.outbox.mu.Unlock()
}

// persistedOutboxEntry is one held draft on disk (outbox.json, mode 0600), so
// held replies survive an mm restart or crash.
type persistedOutboxEntry struct {
	Item    OutboxItem     `json:"item"`
	Account string         `json:"account"`
	Call    mcp.CallParams `json:"call"`
}

func (e *Engine) outboxFile() string { return filepath.Join(e.opt.Layout.State, "outbox.json") }

// saveOutboxLocked writes the queue; e.outbox.mu must be held.
func (e *Engine) saveOutboxLocked() {
	items := make([]persistedOutboxEntry, 0, len(e.outbox.items))
	for _, entry := range e.outbox.items {
		items = append(items, persistedOutboxEntry{Item: entry.item, Account: entry.account, Call: entry.call})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Item.ID < items[j].Item.ID })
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
	var items []persistedOutboxEntry
	if err := json.Unmarshal(data, &items); err != nil {
		e.opt.Logf("mm: could not parse outbox: %v", err)
		return
	}
	auto := e.outboxAutoEnabled()
	now := e.opt.Now()
	companies := map[string]struct{}{}
	e.outbox.mu.Lock()
	if e.outbox.items == nil {
		e.outbox.items = map[string]*outboxEntry{}
	}
	for _, p := range items {
		if p.Item.ID == "" || e.outbox.items[p.Item.ID] != nil {
			continue
		}
		entry := &outboxEntry{item: p.Item, account: p.Account, call: p.Call}
		if !auto {
			entry.item.SendAt = nil
		}
		if entry.item.SendAt != nil {
			wait := entry.item.SendAt.Sub(now)
			if wait < outboxRestoreDelay {
				wait = outboxRestoreDelay
			}
			t := now.Add(wait).UTC()
			entry.item.SendAt = &t
			id := entry.item.ID
			entry.timer = time.AfterFunc(wait, func() { e.autoSendOutbox(id) })
		}
		e.outbox.items[entry.item.ID] = entry
		companies[entry.item.Company] = struct{}{}
	}
	e.saveOutboxLocked()
	e.outbox.mu.Unlock()
	for company := range companies {
		e.Bus.Publish("outbox", map[string]string{"company": company})
	}
}
