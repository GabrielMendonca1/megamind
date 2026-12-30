package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"megamind/node/internal/api"
	"megamind/node/internal/paths"
	"megamind/node/internal/workview"
)

type chunks []string

func (c *chunks) Read(b []byte) (int, error) {
	if len(*c) == 0 {
		return 0, io.EOF
	}
	n := copy(b, (*c)[0])
	if (*c)[0] = (*c)[0][n:]; (*c)[0] == "" {
		*c = (*c)[1:]
	}
	return n, nil
}

func TestReadKeys(t *testing.T) {
	wheel := strings.Repeat("\x1b[<65;10;20M", 500)
	for in, want := range map[string]string{
		"\x1b[A\x1b[Bq\r\x1b[5~\x1b[200~j\r|ad\x1b[201~\t":                "up down q enter pageup paste:j\rad tab",
		"\x1b[H\x1bOF\x1b[1~\x1b[4~\x1bOA":                                "home end home end up",
		"\x1b|\x7f|\x03|ç":                                                "esc backspace quit ç",
		"\x1b[<64;1;2M\x1b[<65;1;2M\x1b[<0;1;2M\x1b[<0;1;2m\x1b[M`!!x":    "wheelup wheeldown x",
		"\x1b[|B\x1b[<6|5;1;2Mj":                                          "down wheeldown j", // cut in the middle
		"\x1b]11;rgb:ffff/fefe/f0f0\x07\x1b]11;rgb:0000/2b2b/3636\x1b\\j": "light dark j",
		wheel + "j": strings.Repeat("wheeldown ", 500) + "j",
	} {
		keys, got := make(chan string), []string{}
		c := chunks(strings.Split(in, "|"))
		go readKeys(&c, keys)
		for k := range keys {
			got = append(got, k)
		}
		if s := strings.Join(got, " "); s != want {
			t.Errorf("%.80q: %.200q", in, s)
		}
	}
}

// What an answer leaves out is not what the last one said at the same place.
func TestWorkTake(t *testing.T) {
	v := &workview.View{}
	if err := workTake(v, "", []byte(`{"approvals":[{"id":"a","title":"A","command":"ls"}]}`)); err != nil {
		t.Fatal(err)
	}
	if err := workTake(v, "", []byte(`{"approvals":[{"id":"b","title":"B"}]}`)); err != nil || v.All.Approvals[0].Command != "" {
		t.Errorf("%v %+v", err, v.All)
	}
	if err := workTake(v, "", []byte(`{`)); err == nil || v.All == nil || v.All.Approvals[0].ID != "b" {
		t.Error("a broken answer took away what was there")
	}
}

// Each thing that goes wrong says what happened and what to do, in words of its own.
func TestWorkTrouble(t *testing.T) {
	seen := map[string]bool{}
	for do, err := range map[string]error{
		"mm daemon": errors.New("connection refused"), "network": &api.Error{Status: 502, Code: "hub_unavailable"}, "update it": &api.Error{Status: 501, Code: "unsupported_feature"},
		"mm login": &api.Error{Status: 404, Code: "not_enrolled"}, "Unlock": &api.Error{Status: 503, Code: "vault_unavailable"}, "Ask its owner.": &api.Error{Status: 403, Code: "forbidden"},
		"another one": &api.Error{Status: 404, Code: "not_found"}, "Restart": &api.Error{Status: 404}, "tell its owner": &api.Error{Status: 500, Code: "hub_error"},
	} {
		var got workview.Trouble
		if !errors.As(workTrouble(err, "arca"), &got) || got.What == "" || !strings.Contains(got.Do, do) || seen[got.What] {
			t.Errorf("%v: %+v", err, got)
		}
		if seen[got.What] = true; strings.Contains(got.Error(), "_") || strings.Contains(got.Error(), "refused") {
			t.Errorf("not plain words: %v", got)
		}
	}
	if got := workTrouble(&api.Error{Status: 401, Code: "hub_error"}, "arca"); !strings.Contains(got.Error(), "mm login") {
		t.Error(got)
	}
	if got := workTrouble(context.DeadlineExceeded, "arca"); !strings.Contains(got.Error(), "does not answer") {
		t.Error(got)
	}
	if err := workTrouble(context.Canceled, "arca"); err != context.Canceled || workTrouble(nil, "arca") != nil {
		t.Error("what is no trouble became one")
	}
}

// --json is what the server said, also what this mm does not know.
func TestWorkPrintsTheNetworkAsJSON(t *testing.T) {
	const said = `{"company":"Omni","links":[{"from":{"person":"a","project":"shop"},"to":{"person":"b","project":"site"},"count":3,"at":"2m"}],"sources":[{"channel":"gmail","project":"shop","person":"a","count":2}],"later":1}`
	root := t.TempDir()
	layout := paths.Layout{Root: root, State: filepath.Join(root, "mm")}
	mm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := map[string]any{"/v1/status": map[string]any{"pid": os.Getpid(), "root": root}, "/v1/companies": []any{map[string]any{"slug": "omni", "enrolled": true}},
			"/v1/companies/omni/work": json.RawMessage(said)}[r.URL.Path]
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer mm.Close()
	ep, _ := json.Marshal(api.Endpoint{URL: mm.URL, Token: "t", PID: os.Getpid()})
	if err := errors.Join(os.MkdirAll(layout.State, 0o700), os.WriteFile(layout.APIFile(), ep, 0o600)); err != nil {
		t.Fatal(err)
	}
	var out, compact bytes.Buffer
	if err := runWork(layout, []string{"--json"}, &out); err != nil {
		t.Fatal(err)
	}
	if err := json.Compact(&compact, out.Bytes()); err != nil || compact.String() != said {
		t.Errorf("%v: %s", err, out.String())
	}
}
