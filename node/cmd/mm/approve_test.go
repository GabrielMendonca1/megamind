package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
	"megamind/node/internal/presence"
	"megamind/node/internal/workview"
)

func TestApproverDecides(t *testing.T) {
	var got map[string]any
	calls := 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		got = nil
		if r.URL.Path != "/v1/companies/omni/approvals/p1" || r.Header.Get("Megamind-Account") != "acc" || json.NewDecoder(r.Body).Decode(&got) != nil {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer hub.Close()
	dir := t.TempDir()
	key := presence.Key{Blob: "blob", Public: "public"}
	signed, refuse := "", false
	a := &approver{client: &api.Client{Endpoint: api.Endpoint{URL: hub.URL}, HTTP: hub.Client()}, account: "acc", layout: paths.Layout{State: dir}, company: engine.CompanyView{Slug: "omni", Name: "Omni"},
		sign: func(_ context.Context, _ string, k presence.Key, reason string, message []byte) (string, error) {
			if refuse {
				return "", presence.ErrRefused
			}
			signed = k.Blob + "|" + reason + "|" + string(message)
			return "sig", nil
		}}
	ask := workview.Approval{ID: "p1", Digest: "d1", Command: "git push"}
	all := workview.Overview{Device: "dev", ApprovalKey: keyCode(key)}

	if err := a.decide(t.Context(), all, ask, true); !errors.Is(err, errNoApprovalKey) || calls != 0 {
		t.Fatalf("without a key: %v, %d calls", err, calls)
	}
	raw, _ := json.Marshal(key)
	if err := os.WriteFile(filepath.Join(dir, "approval-key.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.decide(t.Context(), workview.Overview{Device: "dev", ApprovalKey: "OTHER"}, ask, true); !errors.Is(err, errNoApprovalKey) {
		t.Fatalf("with a key the server does not know: %v", err)
	}
	if err := a.decide(t.Context(), all, ask, true); err != nil || got["signature"] != "sig" || got["approve"] != true || got["digest"] != "d1" {
		t.Fatalf("yes: %v %v", err, got)
	}
	if want := "blob|approve for Omni: git push|megamind approval v1\nomni\ndev\np1\nd1"; signed != want {
		t.Errorf("signed %q", signed)
	}
	refuse, calls = true, 0
	if err := a.decide(t.Context(), all, ask, true); !errors.Is(err, presence.ErrRefused) || calls != 0 {
		t.Errorf("a refused finger: %v, %d calls", err, calls)
	}
	if err := a.decide(t.Context(), all, ask, false); err != nil || got["approve"] != false || got["signature"] != nil {
		t.Errorf("a no needs no finger: %v %v", err, got)
	}
}

func TestHiveApprovalDoesNotCallAPushATest(t *testing.T) {
	a := approver{layout: paths.New(t.TempDir()), company: engine.CompanyView{Name: "Omni"}}
	key := presence.Key{Public: "public", Blob: "blob"}
	raw, _ := json.Marshal(key)
	must(t, os.MkdirAll(a.layout.State, 0700))
	must(t, os.WriteFile(a.keyFile(), raw, 0600))
	reason := ""
	a.sign = func(_ context.Context, _ string, _ presence.Key, why string, _ []byte) (string, error) {
		reason = why
		return "", presence.ErrRefused
	}
	err := a.decide(t.Context(), workview.Overview{ApprovalKey: keyCode(key)}, workview.Approval{Act: "land", Branch: "main", Project: "shop", Command: "go test"}, true)
	if !errors.Is(err, presence.ErrRefused) || reason != "approve for Omni: hive land · shop · main · go test" {
		t.Fatal(err, reason)
	}
}
