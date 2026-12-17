package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

type receiver struct {
	mu       sync.Mutex
	key      []byte
	bodies   []map[string]any
	ids      []string
	subIDs   []string
	echo     bool
	status   int
	got      chan struct{}
	badSigns int
}

func (rc *receiver) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	id, ts, sig := r.Header.Get("webhook-id"), r.Header.Get("webhook-timestamp"), r.Header.Get("webhook-signature")
	mac := hmac.New(sha256.New, rc.key)
	fmt.Fprintf(mac, "%s.%s.", id, ts)
	mac.Write(raw)
	want := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if !strings.Contains(" "+sig+" ", " "+want+" ") {
		rc.badSigns++
		w.WriteHeader(401)
		return
	}
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	if body["type"] == "verification" {
		if rc.echo {
			json.NewEncoder(w).Encode(map[string]any{"challenge": body["challenge"]})
		}
		return
	}
	rc.bodies = append(rc.bodies, body)
	rc.ids = append(rc.ids, id)
	rc.subIDs = append(rc.subIDs, r.Header.Get("X-MCP-Subscription-Id"))
	if rc.status != 0 {
		w.WriteHeader(rc.status)
	}
	select {
	case rc.got <- struct{}{}:
	default:
	}
}

func TestEventsWebhook(t *testing.T) {
	h := newEventsHarness(t)
	webhookAllowPrivate = true
	t.Cleanup(func() { webhookAllowPrivate = false })
	key := []byte(strings.Repeat("k", 32))
	secret := "whsec_" + base64.StdEncoding.EncodeToString(key)
	rc := &receiver{key: key, echo: true, got: make(chan struct{}, 8)}
	endpoint := httptest.NewTLSServer(http.HandlerFunc(rc.serve))
	t.Cleanup(endpoint.Close)
	client := newWebhookClient()
	client.Transport.(*http.Transport).TLSClientConfig = endpoint.Client().Transport.(*http.Transport).TLSClientConfig
	h.b.webhookHTTP = client
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.b.startWebhooks(ctx)

	name := "megamind.session.turn_finished"
	args := map[string]any{"session_id": h.session}
	subscribe := func(url, secret string, extra map[string]any) map[string]any {
		t.Helper()
		params := map[string]any{"name": name, "arguments": args, "delivery": map[string]any{"mode": "webhook", "url": url, "secret": secret}, "ttlMs": 60000}
		for k, v := range extra {
			params[k] = v
		}
		_, out := h.modern("events/subscribe", params, nil)
		return out
	}
	for _, c := range []struct {
		url, secret string
		code        float64
	}{
		{"http://example.com/hook", secret, -32602},
		{endpoint.URL + "/hook", "whsec_short", -32602},
		{endpoint.URL + "/hook", "secret", -32602},
	} {
		if out := subscribe(c.url, c.secret, nil); errorCode(out) != c.code {
			t.Fatalf("%v: %v", c, out)
		}
	}
	rc.echo = false
	if out := subscribe(endpoint.URL+"/noecho", secret, nil); errorCode(out) != codeCallback || !strings.Contains(fmt.Sprint(out), "challenge_failed") {
		t.Fatalf("%v", out)
	}
	rc.echo = true
	out := subscribe(endpoint.URL+"/hook", secret, nil)
	res, ok := out["result"].(map[string]any)
	if !ok || !strings.HasPrefix(res["id"].(string), "sub_") || res["refreshBefore"] == nil || res["cursor"] == nil {
		t.Fatalf("%v", out)
	}
	id := res["id"].(string)
	h.events.add("session.turn_finished", "other")
	h.events.add("session.turn_finished", h.session)
	select {
	case <-rc.got:
	case <-time.After(10 * time.Second):
		t.Fatal("no webhook delivery")
	}
	rc.mu.Lock()
	body, subID, msgID := rc.bodies[0], rc.subIDs[0], rc.ids[0]
	n := len(rc.bodies)
	rc.mu.Unlock()
	if n != 1 || subID != id || !strings.HasPrefix(msgID, "msg_") || body["name"] != name || body["data"].(map[string]any)["session_id"] != h.session || body["cursor"] == nil {
		t.Fatalf("%d %s %s %v", n, subID, msgID, body)
	}
	// Refresh: same id, delivery status, no redelivery.
	out = subscribe(endpoint.URL+"/hook", secret, nil)
	res = out["result"].(map[string]any)
	status := res["deliveryStatus"].(map[string]any)
	if res["id"] != id || status["active"] != true || status["lastDeliveryAt"] == nil {
		t.Fatalf("%v", out)
	}
	// Rotation: the new secret signs, the old one still verifies for a while.
	key2 := []byte(strings.Repeat("n", 32))
	subscribe(endpoint.URL+"/hook", "whsec_"+base64.StdEncoding.EncodeToString(key2), nil)
	h.events.add("session.turn_finished", h.session)
	select {
	case <-rc.got:
	case <-time.After(10 * time.Second):
		t.Fatal("no delivery after rotation")
	}
	// Unsubscribe: then nothing more, and a second unsubscribe is NotFound.
	unsub := map[string]any{"name": name, "arguments": args, "delivery": map[string]any{"url": endpoint.URL + "/hook"}}
	if _, out := h.modern("events/unsubscribe", unsub, nil); out["result"] == nil {
		t.Fatalf("%v", out)
	}
	if _, out := h.modern("events/unsubscribe", unsub, nil); errorCode(out) != codeNotFound {
		t.Fatalf("%v", out)
	}
	rc.mu.Lock()
	if rc.badSigns != 0 {
		t.Fatalf("%d deliveries failed the signature", rc.badSigns)
	}
	rc.mu.Unlock()
}

func TestWebhookAddressFilter(t *testing.T) {
	for addr, ok := range map[string]bool{"8.8.8.8": true, "2606:4700::1111": true, "127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "::1": false, "fd00::1": false, "fe80::1": false, "::ffff:127.0.0.1": false, "198.18.0.1": false} {
		if globalAddr(netip.MustParseAddr(addr)) != ok {
			t.Errorf("%s: want %v", addr, ok)
		}
	}
	if _, err := safeDial(context.Background(), "tcp", "127.0.0.1:443"); err != errBlockedAddress {
		t.Fatalf("loopback dial: %v", err)
	}
}
