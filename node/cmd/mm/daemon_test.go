package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"megamind/node/internal/api"
	"megamind/node/internal/fsx"
	"megamind/node/internal/paths"
)

func TestDaemonExistingLock(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{{"reachable", 200, "status"}, {"unauthorized", 401, "status"}, {"silent", 0, ""},
		{"unrelated", 200, "hello"}, {"missing root", 200, "missing root"},
		{"wrong root", 200, "wrong root"}, {"wrong pid", 200, "wrong pid"}, {"trailing JSON", 200, "trailing"}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MEGAMIND_HOME", t.TempDir())
			layout, err := paths.Resolve()
			if err != nil {
				t.Fatal(err)
			}
			if err := fsx.ProtectDir(layout.State); err != nil {
				t.Fatal(err)
			}
			lock, err := fsx.TryLock(layout.LockFile())
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Unlock()
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/v1/status" || r.Header.Get("Authorization") != "Bearer local-fixture" {
					t.Error("incorrect authenticated status request")
					w.WriteHeader(401)
					return
				}
				w.WriteHeader(tc.status)
				pid, root := os.Getpid(), layout.Root
				switch tc.body {
				case "hello":
					fmt.Fprint(w, "unrelated service")
					return
				case "missing root":
					root = ""
				case "wrong root":
					root += "-other"
				case "wrong pid":
					pid++
				}
				fmt.Fprintf(w, `{"pid":%d,"root":%q,"version":"fixture"}`, pid, root)
				if tc.body == "trailing" {
					fmt.Fprint(w, "{}")
				}
			}))
			defer s.Close()
			ep, _ := json.Marshal(api.Endpoint{URL: s.URL, Token: "local-fixture", PID: os.Getpid()})
			if err := fsx.WriteFile(layout.APIFile(), ep); err != nil {
				t.Fatal(err)
			}
			if tc.status == 0 {
				s.Close()
			}
			var out bytes.Buffer
			err = run([]string{"daemon"}, &out)
			if tc.name == "reachable" {
				want := fmt.Sprintf("mm daemon already running for %s (pid %d); attach via api.json\n", layout.Root, os.Getpid())
				if err != nil || out.String() != want {
					t.Fatalf("stdout=%q error=%v", &out, err)
				}
			} else if err == nil || err.Error() != "an mm daemon already runs for this MEGAMIND_HOME" || out.Len() != 0 {
				t.Fatalf("stdout=%q error=%v", &out, err)
			}
		})
	}
}
