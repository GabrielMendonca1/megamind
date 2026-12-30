package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"megamind/node/internal/api"
	"megamind/node/internal/fake"
	"megamind/node/internal/fsx"
	"megamind/node/internal/paths"
)

func TestHiveWork(t *testing.T) {
	site := fake.New()
	t.Cleanup(site.Close)
	site.Names["omni"] = "Omni"
	site.Members[docAcc] = []string{"omni"}
	e, _ := startDaemon(t, site)
	_, done, err := e.StartLogin(t.Context(), "", true)
	must(t, err)
	must(t, <-done)
	const hive = `{"on":true,"computer":"omni-vm","there":true,"quiet":false,"runs":3,"signals":[{"key":"a","kind":"github_check","project":"shop","state":"working","task":"abc","text":"Testing","at":"2m","outside":false}],"later":1}`
	site.Lock(func() {
		site.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.RequestURI() != "/api/omni/person/work" {
				t.Error(r.Method, r.URL)
				return
			}
			w.Header().Set("Megamind-Person-API", "1")
			fmt.Fprintf(w, `{"company":"Omni","hive":%s}`, hive)
		})
	})
	var out, compact bytes.Buffer
	must(t, run([]string{"hive", "--company", "omni"}, &out))
	if !strings.Contains(out.String(), "GitHub check") || !strings.Contains(out.String(), "Testing") || strings.Contains(out.String(), "\x1b") {
		t.Fatal(out.String())
	}
	out.Reset()
	must(t, run([]string{"hive", "--json"}, &out))
	must(t, json.Compact(&compact, out.Bytes()))
	if compact.String() != hive {
		t.Fatal(compact.String())
	}
	if err := run([]string{"hive", "quiet"}, &out); err == nil || !strings.Contains(err.Error(), "support") {
		t.Fatal("sent new fields to an old server", err)
	}
}

// Local routes under construction in the engine use the account from when the person opened the screen.
func TestHiveCommands(t *testing.T) {
	layout := paths.New(t.TempDir())
	must(t, fsx.ProtectDir(layout.State))
	calls := make(chan string, 8)
	mm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/status":
			fmt.Fprintf(w, `{"root":%q,"pid":%d,"account":{"id":"acc"}}`, layout.Root, os.Getpid())
			return
		case "/v1/companies":
			fmt.Fprint(w, `[{"slug":"omni","enrolled":true,"features":["hive_v1"]}]`)
			return
		}
		if r.Header.Get("Megamind-Account") != "acc" {
			t.Error("lost account")
		}
		raw, _ := io.ReadAll(r.Body)
		calls <- strings.TrimSpace(r.Method + " " + r.URL.Path + " " + string(raw))
		fmt.Fprint(w, `{"on":true,"folder":"/repos","projects":[{"id":"shop","folder":"/repos/shop"},{"id":"blog","error":"login required"},{"id":"site"}]}`)
	}))
	defer mm.Close()
	ep, _ := json.Marshal(api.Endpoint{URL: mm.URL, PID: os.Getpid(), Token: "test"})
	must(t, fsx.WriteFile(layout.APIFile(), ep))
	for args, want := range map[string]string{"quiet": `POST /v1/companies/omni/hive {"quiet":true}`, "quiet --off": `POST /v1/companies/omni/hive {"quiet":false}`, "stop --company omni": `POST /v1/companies/omni/hive {"stop":true}`, "projects on": `PUT /v1/companies/omni/hive/projects {"on":true}`, "projects off": `PUT /v1/companies/omni/hive/projects {"on":false}`, "projects status": `GET /v1/companies/omni/hive/projects`} {
		var out bytes.Buffer
		must(t, runHive(layout, strings.Fields(args), &out))
		if got := <-calls; got != want {
			t.Fatal(got, want)
		}
		if strings.HasPrefix(args, "projects") && (!strings.Contains(out.String(), "/repos/shop") || !strings.Contains(out.String(), "login required") || !strings.Contains(out.String(), "not here yet")) {
			t.Fatal(out.String())
		}
	}
	for _, args := range []string{"projects", "projects reset", "quiet --json", "stop --off", "start", "connect --json"} {
		if err := runHive(layout, strings.Fields(args), io.Discard); err == nil {
			t.Fatal(args)
		}
	}
}
