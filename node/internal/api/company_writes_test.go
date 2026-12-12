package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"slices"
	"testing"
	"time"

	"megamind/node/internal/engine"
)

func TestAccountBoundCompanyWrites(t *testing.T) {
	const other = "acc_bbbbbbbbbbbbbbbbbbbb"
	const prefs = "/v1/companies/lumen/prefs"
	const folder = "/v1/companies/lumen/projects/site/folder"
	c, _, hub, _ := start(t)
	hub.Lock(func() { hub.Members[other] = []string{"lumen"} })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	login := func(account string) {
		t.Helper()
		var in struct {
			URL string `json:"authorize_url"`
		}
		sessionCall(t, c, "POST", "/v1/account/login", map[string]bool{"open_browser": false}, &in)
		if err := hub.Authorize(account, in.URL); err != nil {
			t.Fatal(err)
		}
		for {
			var st engine.StatusView
			sessionCall(t, c, "GET", "/v1/status", nil, &st)
			if st.SignedIn && st.Account != nil && st.Account.ID == account && st.Login.State == "done" {
				return
			}
			if ctx.Err() != nil || st.Login.State == "failed" {
				t.Fatalf("login %s: %+v", account, st.Login)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	write := func(method, path string, account *string, body any, statusCode int, code string, out any) {
		t.Helper()
		var data []byte
		if body != nil {
			var err error
			data, err = json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
		}
		r, err := http.NewRequestWithContext(ctx, method, c.Endpoint.URL+path, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
		r.Header.Set("Content-Type", "application/json")
		if account != nil {
			r.Header.Set("Megamind-Account", *account)
		}
		res, err := c.HTTP.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		var failure Error
		if code != "" {
			_ = json.Unmarshal(raw, &failure)
		}
		if res.StatusCode != statusCode || failure.Code != code {
			t.Errorf("%s %s: got %d %s, want %d %s", method, path, res.StatusCode, raw, statusCode, code)
		} else if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	ptr := func(s string) *string { return &s }
	login(acc)
	login(other)
	sessionCall(t, c, "POST", "/v1/account/switch", map[string]string{"account": acc}, nil)
	var st engine.StatusView
	sessionCall(t, c, "GET", "/v1/status", nil, &st)
	if !slices.Contains(st.Features, "account_bound_company_writes_v1") {
		t.Error("status does not advertise account_bound_company_writes_v1")
	}
	stale := st.Account.ID
	// Start the PUT on A, wait for the server to read its body, then switch to
	// B before completing the body. An account check before decoding is not enough.
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	ready := make(chan struct{})
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{Got100Continue: func() { close(ready) }})
	r, err := http.NewRequestWithContext(traced, "PUT", c.Endpoint.URL+prefs, reader)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Expect", "100-continue")
	r.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Megamind-Account", stale)
	done := make(chan error, 1)
	go func() {
		res, err := c.HTTP.Do(r)
		if err == nil {
			defer res.Body.Close()
			failure := &Error{Status: res.StatusCode}
			_ = json.NewDecoder(res.Body).Decode(failure)
			if failure.Status != 409 || failure.Code != "account_changed" {
				err = fmt.Errorf("got %d %s, want 409 account_changed", failure.Status, failure.Code)
			}
		}
		done <- err
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("PUT ended before decoding: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	sessionCall(t, c, "POST", "/v1/account/switch", map[string]string{"account": other}, nil)
	if _, err := io.WriteString(writer, `{"auto_open":"all"}`); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	if err := <-done; err != nil {
		t.Errorf("in-flight PUT after switch: %v", err)
	}

	base := t.TempDir()
	mapped := t.TempDir()
	canonical, err := engine.CanonicalFolder(mapped)
	if err != nil {
		t.Fatal(err)
	}
	var companies []engine.CompanyView
	sessionCall(t, c, "GET", "/v1/companies", nil, &companies)
	if len(companies) != 1 || companies[0].AutoOpen != "projects" {
		t.Errorf("in-flight write changed the new profile: %+v", companies)
	}
	companies = nil
	write("PUT", prefs, ptr(other), map[string]string{"auto_open": "off", "base_folder": base}, 200, "", &companies)
	if len(companies) != 1 || companies[0].AutoOpen != "off" || companies[0].BaseFolder == "" {
		t.Fatalf("prefs response: %+v", companies)
	}
	var mapping map[string]string
	write("PUT", folder, ptr(other), map[string]string{"folder": mapped}, 200, "", &mapping)
	if mapping["folder"] != canonical {
		t.Fatalf("mapping response: %+v", mapping)
	}
	wantBase := companies[0].BaseFolder
	wrong := t.TempDir()
	changes := []struct {
		method, path string
		body         any
	}{
		{"PUT", prefs, map[string]string{"auto_open": "all", "base_folder": wrong}},
		{"PUT", folder, map[string]string{"folder": wrong}},
		{"DELETE", folder, nil},
	}
	for _, change := range changes {
		write(change.method, change.path, nil, change.body, 400, "account_required", nil)
		write(change.method, change.path, ptr(""), change.body, 400, "account_required", nil)
		write(change.method, change.path, &stale, change.body, 409, "account_changed", nil)
	}
	companies = nil
	sessionCall(t, c, "GET", "/v1/companies", nil, &companies)
	if len(companies) != 1 || companies[0].AutoOpen != "off" || companies[0].Projects["site"] != canonical || companies[0].BaseFolder != wantBase {
		t.Errorf("rejected writes changed the new profile: %+v", companies)
	}
	hub.Lock(func() {
		for _, dev := range hub.Devices {
			if dev.Account == other && !dev.Revoked {
				if dev.Prefs["auto_open"] != "off" {
					t.Errorf("rejected writes changed hub prefs, or valid write did not push: %+v", dev.Prefs)
				}
				return
			}
		}
		t.Error("new profile has no enrolled hub device")
	})
	write("DELETE", folder, ptr(other), nil, 204, "", nil)
	companies = nil
	sessionCall(t, c, "GET", "/v1/companies", nil, &companies)
	if len(companies) != 1 || len(companies[0].Projects) != 0 {
		t.Errorf("valid DELETE left the mapping: %+v", companies)
	}
	sessionCall(t, c, "POST", "/v1/account/logout", nil, nil)
	for _, change := range changes {
		write(change.method, change.path, ptr(other), change.body, 409, "account_changed", nil)
	}
}
