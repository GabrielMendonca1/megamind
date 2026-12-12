package main

import (
	"encoding/base64"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestConnectorOAuthQuotas(t *testing.T) {
	t.Setenv("BROKER_PUBLIC_URL", "https://broker.example/megamind")
	t.Setenv("BROKER_PERSONAL_PUBLIC_URL", "https://broker.example/pessoal")
	t.Setenv("BROKER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("BROKER_DB", t.TempDir()+"/broker.sqlite")
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newBroker(c)
	if err != nil {
		t.Fatal(err)
	}
	defer b.db.Close()
	h := b.handler()
	call := func(method, target, route, ip, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		r.RemoteAddr = ip + ":1234"
		r.Header.Set("X-Megamind-Route", route)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	dcr := func(route, ip string) *httptest.ResponseRecorder {
		endpoint := "/oauth/register"
		if route == "pessoal" {
			endpoint = "/pessoal" + endpoint
		}
		return call("POST", endpoint, route, ip, `{"redirect_uris":["`+claude+`"]}`)
	}
	register := func(route, ip string) string {
		t.Helper()
		w := dcr(route, ip)
		if w.Code != 201 {
			t.Fatalf("DCR %s: %d %s", route, w.Code, w.Body)
		}
		return jsonAs[registered](t, w.Body.Bytes()).ID
	}
	auth := func(route, id, ip string) *httptest.ResponseRecorder {
		path := "/oauth/authorize"
		if route == "pessoal" {
			path = "/pessoal" + path
		}
		q := url.Values{"client_id": {id}, "redirect_uri": {claude}, "response_type": {"code"}, "code_challenge_method": {"S256"}, "code_challenge": {pkce}}
		return call("GET", path+"?"+q.Encode(), route, ip, "")
	}
	first := register("pessoal", "192.0.2.1")
	second := register("pessoal", "192.0.2.1")
	for i := range pendingDCR + 1 {
		register("megamind", "192.0.3."+strconv.Itoa(10+i/10))
	}
	exists := func(id string) bool {
		t.Helper()
		var found bool
		if err := b.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM clients WHERE id=?)`, id).Scan(&found); err != nil {
			t.Fatal(err)
		}
		return found
	}
	if !exists(first) {
		t.Fatal("DCR do Megamind despejou Pessoal")
	}
	register("megamind", "192.0.2.1")
	for range dcrPerIP - 1 {
		register("megamind", "192.0.2.1")
	}
	if w := dcr("megamind", "192.0.2.1"); w.Code != 429 {
		t.Fatalf("DCR por IP: %d", w.Code)
	}
	for range pendingPersonalDCR - 1 {
		register("pessoal", "192.0.2.2")
	}
	if exists(first) || !exists(second) {
		t.Fatal("expulsão na audience incorreta")
	}
	for conn, want := range map[connector]int{b.megamind(): 200, b.personal: 20} {
		var n int
		if err := b.db.QueryRow(`SELECT COUNT(*) FROM clients WHERE audience=?`, conn.resource()).Scan(&n); err != nil || n != want {
			t.Fatalf("DCR %s: %d (%v)", conn.path, n, err)
		}
	}
	// Hold 30 Megamind flows from one IP. Another audience still has capacity.
	a := register("megamind", "192.0.2.240")
	m := register("megamind", "192.0.2.240")
	for i := range 30 {
		id := a
		if i >= 20 {
			id = m
		}
		if w := auth("megamind", id, "192.0.2.250"); w.Code != 303 {
			t.Fatalf("Megamind authorize: %d", w.Code)
		}
	}
	if w := auth("megamind", m, "192.0.2.250"); w.Code != 429 {
		t.Fatalf("fluxo por IP: %d", w.Code)
	}
	b.flowMu.Lock()
	added := b.addFlow(&flow{id: "personal-test", client: second, audience: b.personal.resource(), ip: "192.0.2.250", expires: time.Now().Add(flowTTL)})
	b.flowMu.Unlock()
	if !added {
		t.Fatal("fluxo do Megamind bloqueou Pessoal")
	}
	for range 10 {
		if !b.personalAuthorizeAllowed(b.personal, "192.0.2.251", second) {
			t.Fatal("limite pessoal antecipado")
		}
	}
	if w := auth("pessoal", second, "192.0.2.252"); w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("limite pessoal por cliente: %d", w.Code)
	}
	another := register("pessoal", "192.0.2.242")
	if w := auth("pessoal", another, "192.0.2.251"); w.Code != 429 {
		t.Fatalf("limite pessoal por IP: %d", w.Code)
	}
}

func TestPendingFlowCapacityIsReservedPerAudience(t *testing.T) {
	b := &broker{config: config{publicURL: "https://broker.example/megamind", personal: connector{url: "https://broker.example/pessoal", personal: true}}, flows: map[string]*flow{}}
	b.flowMu.Lock()
	defer b.flowMu.Unlock()
	fill := func(conn connector, limit int) {
		t.Helper()
		add := func(i int) bool {
			id := conn.resource() + ":" + strconv.Itoa(i)
			return b.addFlow(&flow{id: id, client: id, ip: id, audience: conn.resource(), expires: time.Now().Add(flowTTL)})
		}
		for i := range limit {
			if !add(i) {
				t.Fatalf("%s recusou fluxo %d antes do teto %d", conn.url, i+1, limit)
			}
		}
		if add(limit) {
			t.Fatalf("%s aceitou mais de %d fluxos", conn.url, limit)
		}
	}
	fill(b.megamind(), 900)
	fill(b.personal, 124)
}
