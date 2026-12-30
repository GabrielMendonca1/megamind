package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestPersonRoutes(t *testing.T) {
	c, hub := proxyFixture(t)
	const base = "/v1/companies/lumen"
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/people", ""}, {"GET", "/work?task=abc", ""}, {"GET", "/hive", ""}, {"POST", "/hive", `{"quiet":true}`}, {"POST", "/approvals/abc", `{"approve":false}`}, {"GET", "/conversations", ""}, {"GET", "/conversations/@enzo/messages?since=abc", ""}, {"POST", "/messages", `{"to":"@enzo","body":"oi"}`}, {"POST", "/requests", `{"to":"@enzo","project_id":"catalog","title":"Check","body":"please check"}`}, {"GET", "/spaces?project=catalog", ""}, {"GET", "/spaces/abc", ""}, {"POST", "/spaces", `{"project":"catalog","name":"test","branch":"main"}`}, {"POST", "/spaces/abc/join", ""}, {"POST", "/spaces/abc/leave", ""}, {"DELETE", "/spaces/abc", ""}} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			onHub(hub, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.RequestURI() != "/api/lumen/person"+tc.path || r.Method != tc.method {
					t.Errorf("hub route %s %s", r.Method, r.URL.RequestURI())
				}
				if got := r.Header.Get("Authorization"); got == "Bearer "+c.Endpoint.Token || !strings.HasPrefix(got, "Bearer ") {
					t.Error("wrong device authentication")
				}
				body, _ := io.ReadAll(r.Body)
				if string(body) != tc.body {
					t.Errorf("body %s", body)
				}
				w.Header().Set("Megamind-Person-API", "1")
				w.Header().Set("Megamind-Person-Features", "group_post,person_requests")
				fmt.Fprint(w, `{"ok":true}`)
			})
			r := proxyRequest(t, c, t.Context(), tc.method, base+tc.path, strings.NewReader(tc.body))
			if tc.method == "GET" {
				r.Header.Del("Megamind-Account")
			}
			res := readProxyResult(c, r)
			if res.status != 200 || !strings.Contains(res.body, `"ok":true`) {
				t.Fatalf("unexpected response: %+v", res)
			}
		})
	}
}
func TestPersonRouteErrors(t *testing.T) {
	c, hub := proxyFixture(t)
	const path = "/v1/companies/lumen/spaces"
	hub.Lock(func() { hub.ProxyHandler = http.NotFoundHandler() })
	check := func(method, path, account string, status int, code string) {
		t.Helper()
		r := proxyRequest(t, c, t.Context(), method, path, nil)
		r.Header.Set("Megamind-Account", account)
		res := readProxyResult(c, r)
		var p apiError
		if res.status != status || json.Unmarshal([]byte(res.body), &p) != nil || p.Error != code {
			t.Fatalf("want %d %s, got %+v", status, code, res)
		}
	}
	check("GET", path, acc, 501, "unsupported_feature")
	check("POST", path, "", 400, "account_required")
	check("POST", path, "stale-account", 409, "account_changed")
	check("GET", path+"/%2e%2e", acc, 400, "invalid_request")
	onHub(hub, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Megamind-Person-API", "1")
		w.WriteHeader(404)
		fmt.Fprint(w, `{"error":{"code":"not_found","message":"Not found."}}`)
	})
	check("GET", path+"/missing", acc, 404, "not_found")
}

// mm hive projects: the person's own token, on the account they see.
func TestHiveProjectsRoute(t *testing.T) {
	c, _ := proxyFixture(t)
	const path = "/v1/companies/lumen/hive/projects"
	call := func(method, account, body string, status int, want string) {
		t.Helper()
		r := proxyRequest(t, c, t.Context(), method, path, strings.NewReader(body))
		r.Header.Set("Megamind-Account", account)
		if res := readProxyResult(c, r); res.status != status || !strings.Contains(res.body, want) {
			t.Fatalf("%s %s: %+v", method, body, res)
		}
	}
	call("GET", acc, "", 200, `{"on":false,"folder":`)
	call("PUT", acc, `{}`, 400, "invalid_request")
	call("PUT", "stale-account", `{"on":true}`, 409, "account_changed")
	call("PUT", acc, `{"on":true}`, 200, `{"on":true,"folder":`)
	call("GET", acc, "", 200, `{"on":true,"folder":`)
}
