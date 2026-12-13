package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"megamind/node/internal/engine"
	"megamind/node/internal/fake"
)

func startOutboxFixture(t *testing.T, hold time.Duration) (*Client, *fake.Server, *engine.Engine, string) {
	t.Helper()
	c, e, hub, _ := startWithOptions(t, nil, func(opt *engine.Options) { opt.OutboxHold = hold })
	cwd := t.TempDir()
	signInMappedSession(t, c, cwd)
	openSession(t, c, sessionA, cwd, "pi", os.Getpid())
	return c, hub, e, sessionA
}

func callMCPReply(t *testing.T, c *Client, sid, reqID, status, result string) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "reply",
			"arguments": map[string]any{
				"company":    "lumen",
				"session_id": sid,
				"id":         reqID,
				"status":     status,
				"result":     result,
			},
		},
	})
	req, err := http.NewRequest(http.MethodPost, c.Endpoint.URL+"/mcp", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("bad mcp json (%d): %s", resp.StatusCode, string(raw))
	}
	return resp.StatusCode, out
}

func doAPIJSON(t *testing.T, c *Client, method, path string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.Endpoint.URL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func TestOutboxLifecycleAndAutoSend(t *testing.T) {
	c, hub, _, sid := startOutboxFixture(t, 120*time.Millisecond)

	// 1. /v1/status advertises outbox_v1
	code, raw := doAPIJSON(t, c, http.MethodGet, "/v1/status", nil)
	if code != 200 {
		t.Fatalf("status %d: %s", code, raw)
	}
	var st engine.StatusView
	if err := json.Unmarshal(raw, &st); err != nil || !slices.Contains(st.Features, "outbox_v1") {
		t.Fatalf("expected outbox_v1 in features, got %+v", st.Features)
	}

	// Subscribe to SSE /v1/events to verify `event: outbox` emissions.
	sseCtx, sseCancel := context.WithCancel(t.Context())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, c.Endpoint.URL+"/v1/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
	sseResp, err := (&http.Client{}).Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	outboxEvents := make(chan string, 32)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		var ev string
		for sc.Scan() {
			line := sc.Text()
			if name, ok := strings.CutPrefix(line, "event: "); ok {
				ev = strings.TrimSpace(name)
			} else if data, ok := strings.CutPrefix(line, "data: "); ok && ev == "outbox" {
				outboxEvents <- data
				ev = ""
			}
		}
	}()

	var mu sync.Mutex
	var hubReplies []map[string]any
	sentAccepted := false
	openRequests := []map[string]any{
		{
			"id":              "req_other_1",
			"title":           "Checar deploy",
			"from_owner":      "user_danilo",
			"from_owner_name": "Danilo",
		},
		{
			"id":              "req_self_1",
			"title":           "Meu proprio pedido",
			"from_owner":      "u_1", // fake.Server sets Device.User = "u_1"
			"from_owner_name": "Gabriel",
		},
		{
			"id":              "req_other_2",
			"title":           "Revisar PR",
			"from_owner":      "user_bernardo",
			"from_owner_name": "Bernardo",
		},
		{
			"id":              "req_sent",
			"title":           "Ainda nao aceito",
			"from_owner":      "user_danilo",
			"from_owner_name": "Danilo",
		},
		{
			"id":              "req_reject",
			"title":           "Hub recusa",
			"from_owner":      "user_danilo",
			"from_owner_name": "Danilo",
		},
		{
			"id":              "req_other_3",
			"title":           "Descartar rascunho",
			"from_owner":      "user_danilo",
			"from_owner_name": "Danilo",
		},
	}

	// Discover the enrolled device's exact user id so req_self_1 matches it.
	code, compsRaw := doAPIJSON(t, c, http.MethodGet, "/v1/companies", nil)
	if code != 200 {
		t.Fatalf("companies %d: %s", code, compsRaw)
	}
	var comps []engine.CompanyView
	_ = json.Unmarshal(compsRaw, &comps)
	myUser := comps[0].User
	openRequests[1]["from_owner"] = myUser

	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/lumen/me/requests") {
				_ = json.NewEncoder(w).Encode(map[string]any{"items": openRequests})
				return
			}
			if r.Method == http.MethodPost && r.URL.Path == "/api/lumen/mcp" {
				var rpc struct {
					ID     any    `json:"id"`
					Method string `json:"method"`
					Params struct {
						Name      string         `json:"name"`
						Arguments map[string]any `json:"arguments"`
					} `json:"params"`
				}
				_ = json.NewDecoder(r.Body).Decode(&rpc)
				if rpc.Method == "tools/call" && rpc.Params.Name == "reply" {
					id, _ := rpc.Params.Arguments["id"].(string)
					st, _ := rpc.Params.Arguments["status"].(string)
					conflict := func(allowed []string) {
						_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": map[string]any{
							"isError": true,
							"content": []map[string]any{{"type": "text", "text": mustJSON(map[string]any{"error": map[string]any{"code": "conflict", "message": "Cannot change request status", "detail": map[string]any{"allowed": allowed}}})}},
						}})
					}
					mu.Lock()
					if id == "req_reject" && st != "accepted" {
						mu.Unlock()
						conflict([]string{"done"})
						return
					}
					if id == "req_sent" && (st == "done" || st == "failed") && !sentAccepted {
						mu.Unlock()
						conflict([]string{"accepted", "declined"})
						return
					}
					if id == "req_sent" && st == "accepted" {
						sentAccepted = true
					}
					hubReplies = append(hubReplies, rpc.Params.Arguments)
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      rpc.ID,
						"result": map[string]any{
							"structuredContent": map[string]any{
								"id":     rpc.Params.Arguments["id"],
								"status": rpc.Params.Arguments["status"],
								"result": rpc.Params.Arguments["result"],
							},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": map[string]any{"ok": true}})
				return
			}
			w.WriteHeader(404)
		})
	})

	// 2. Self-to-self request passes straight through to the hub (NOT held).
	code, resp := callMCPReply(t, c, sid, "req_self_1", "done", "auto ok")
	if code != 200 {
		t.Fatalf("self reply %d: %+v", code, resp)
	}
	mu.Lock()
	if len(hubReplies) != 1 || hubReplies[0]["id"] != "req_self_1" {
		t.Fatalf("expected self reply straight to hub, got %+v", hubReplies)
	}
	mu.Unlock()

	// 3. Cross-person non-final status (accepted) passes straight through.
	code, _ = callMCPReply(t, c, sid, "req_other_1", "accepted", "")
	if code != 200 {
		t.Fatalf("accepted reply %d", code)
	}
	mu.Lock()
	if len(hubReplies) != 2 || hubReplies[1]["status"] != "accepted" {
		t.Fatalf("expected accepted straight to hub, got %+v", hubReplies)
	}
	mu.Unlock()

	// 4. Cross-person final reply (done + result) is HELD, does NOT reach hub yet,
	//    returns held text to agent, emits `event: outbox`, then AUTO-SENDS!
	code, resp = callMCPReply(t, c, sid, "req_other_1", "done", "deploy validado")
	if code != 200 {
		t.Fatalf("held reply %d: %+v", code, resp)
	}
	respText, _ := json.Marshal(resp)
	if !strings.Contains(string(respText), "held: sends in") || !strings.Contains(string(respText), "stops it") {
		t.Fatalf("expected held agent message, got %s", respText)
	}
	mu.Lock()
	if len(hubReplies) != 2 {
		t.Fatalf("draft must NOT hit hub before hold expires, got %+v", hubReplies)
	}
	mu.Unlock()

	// Confirm GET /v1/outbox lists the item with send_at != nil
	code, raw = doAPIJSON(t, c, http.MethodGet, "/v1/outbox", nil)
	if code != 200 {
		t.Fatalf("outbox %d: %s", code, raw)
	}
	var ob engine.OutboxView
	_ = json.Unmarshal(raw, &ob)
	if !ob.Auto || len(ob.Items) != 1 || ob.Items[0].RequestID != "req_other_1" || ob.Items[0].ToName != "Danilo" || ob.Items[0].SendAt == nil {
		t.Fatalf("unexpected outbox view: %+v", ob)
	}
	select {
	case ev := <-outboxEvents:
		if !strings.Contains(ev, `"company":"lumen"`) {
			t.Fatalf("unexpected outbox sse: %s", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for outbox SSE event")
	}

	// Wait for auto-send timer (120ms) to fire automatically!
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(hubReplies)
		mu.Unlock()
		if n == 3 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	if len(hubReplies) != 3 || hubReplies[2]["id"] != "req_other_1" || hubReplies[2]["result"] != "deploy validado" {
		t.Fatalf("expected auto-sent reply on hub, got %+v", hubReplies)
	}
	mu.Unlock()

	// 5. Hold stops countdown -> Edit + Send immediately returns hub reply R
	callMCPReply(t, c, sid, "req_other_2", "done", "rascunho inicial")
	_, raw = doAPIJSON(t, c, http.MethodGet, "/v1/outbox", nil)
	_ = json.Unmarshal(raw, &ob)
	if len(ob.Items) != 1 {
		t.Fatalf("expected 1 held item, got %+v", ob)
	}
	id2 := ob.Items[0].ID

	code, raw = doAPIJSON(t, c, http.MethodPost, "/v1/outbox/"+id2+"/hold", nil)
	if code != 200 {
		t.Fatalf("hold %d: %s", code, raw)
	}
	var held engine.OutboxItem
	_ = json.Unmarshal(raw, &held)
	if held.SendAt != nil {
		t.Fatalf("expected send_at null after hold, got %+v", held)
	}
	// Sleep past hold duration to prove timer truly stopped.
	time.Sleep(220 * time.Millisecond)
	mu.Lock()
	if len(hubReplies) != 3 {
		t.Fatalf("held draft auto-sent unexpectedly: %+v", hubReplies)
	}
	mu.Unlock()

	// Send immediately with edited text
	code, raw = doAPIJSON(t, c, http.MethodPost, "/v1/outbox/"+id2+"/send", map[string]string{"result": "texto editado pelo Gabriel"})
	if code != 200 || !strings.Contains(string(raw), "texto editado pelo Gabriel") {
		t.Fatalf("send %d: %s", code, raw)
	}
	mu.Lock()
	if len(hubReplies) != 4 || hubReplies[3]["result"] != "texto editado pelo Gabriel" {
		t.Fatalf("expected edited text on hub, got %+v", hubReplies)
	}
	mu.Unlock()

	// 6. PUT /v1/outbox/settings {"auto":false} -> new item has send_at: null; DELETE discards cleanly
	code, raw = doAPIJSON(t, c, http.MethodPut, "/v1/outbox/settings", map[string]bool{"auto": false})
	if code != 200 || !strings.Contains(string(raw), `"auto":false`) {
		t.Fatalf("settings %d: %s", code, raw)
	}
	callMCPReply(t, c, sid, "req_other_3", "failed", "nao consegui rodar")
	_, raw = doAPIJSON(t, c, http.MethodGet, "/v1/outbox", nil)
	_ = json.Unmarshal(raw, &ob)
	if ob.Auto || len(ob.Items) != 1 || ob.Items[0].SendAt != nil {
		t.Fatalf("expected auto=false and send_at=null, got %+v", ob)
	}
	id3 := ob.Items[0].ID
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	if len(hubReplies) != 4 {
		t.Fatalf("auto=false item must not auto-send, got %+v", hubReplies)
	}
	mu.Unlock()

	// Discard draft -> queue empty, hub never saw req_other_3
	code, _ = doAPIJSON(t, c, http.MethodDelete, "/v1/outbox/"+id3, nil)
	if code != 200 {
		t.Fatalf("delete %d", code)
	}
	_, raw = doAPIJSON(t, c, http.MethodGet, "/v1/outbox", nil)
	_ = json.Unmarshal(raw, &ob)
	if len(ob.Items) != 0 {
		t.Fatalf("expected empty outbox after delete, got %+v", ob)
	}
	mu.Lock()
	if len(hubReplies) != 4 {
		t.Fatalf("discarded draft reached hub: %+v", hubReplies)
	}
	mu.Unlock()

	// 7. A final reply to a never-accepted request: mm accepts first, then sends.
	callMCPReply(t, c, sid, "req_sent", "done", "feito sem aceitar antes")
	_, raw = doAPIJSON(t, c, http.MethodGet, "/v1/outbox", nil)
	_ = json.Unmarshal(raw, &ob)
	if len(ob.Items) != 1 || ob.Items[0].RequestID != "req_sent" {
		t.Fatalf("expected req_sent held, got %+v", ob)
	}
	code, raw = doAPIJSON(t, c, http.MethodPost, "/v1/outbox/"+ob.Items[0].ID+"/send", map[string]any{})
	if code != 200 || !strings.Contains(string(raw), "feito sem aceitar antes") {
		t.Fatalf("send after auto-accept %d: %s", code, raw)
	}
	mu.Lock()
	n := len(hubReplies)
	if n != 6 || hubReplies[4]["status"] != "accepted" || hubReplies[5]["status"] != "done" {
		t.Fatalf("expected accepted then done, got %+v", hubReplies)
	}
	mu.Unlock()

	// 8. A hub refusal never loses the reply: 409 and the draft stays held.
	callMCPReply(t, c, sid, "req_reject", "done", "nao pode")
	_, raw = doAPIJSON(t, c, http.MethodGet, "/v1/outbox", nil)
	_ = json.Unmarshal(raw, &ob)
	if len(ob.Items) != 1 {
		t.Fatalf("expected req_reject held, got %+v", ob)
	}
	rid := ob.Items[0].ID
	code, raw = doAPIJSON(t, c, http.MethodPost, "/v1/outbox/"+rid+"/send", map[string]any{})
	if code != 409 || !strings.Contains(string(raw), `"hub_rejected"`) || !strings.Contains(string(raw), `"conflict"`) {
		t.Fatalf("expected 409 hub_rejected, got %d: %s", code, raw)
	}
	_, raw = doAPIJSON(t, c, http.MethodGet, "/v1/outbox", nil)
	_ = json.Unmarshal(raw, &ob)
	if len(ob.Items) != 1 || ob.Items[0].ID != rid || ob.Items[0].SendAt != nil {
		t.Fatalf("refused draft must stay held, got %+v", ob)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
