package api

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"reflect"

	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOnboardAPIAuthPlanApplyAndAnnouncements(t *testing.T) {
	c, e, site, layout := start(t)
	t.Setenv("HOME", filepath.Dir(layout.Root))
	t.Setenv("USERPROFILE", filepath.Dir(layout.Root))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	path := "/v1/onboard/plan"
	resp, err := http.Get(c.Endpoint.URL + path)
	must(t, err)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("unauthenticated status: %d", resp.StatusCode)
	}
	sc := subscribe(t, c, ctx, "")
	readPlan := func() map[string]json.RawMessage {
		t.Helper()
		for sc.Scan() {
			if sc.Text() != "event: onboard" {
				continue
			}
			if !sc.Scan() {
				break
			}
			var plan map[string]json.RawMessage
			must(t, json.Unmarshal([]byte(strings.TrimPrefix(sc.Text(), "data: ")), &plan))
			return plan
		}
		t.Fatalf("missing onboard event: %v", sc.Err())
		return nil
	}
	must(t, c.Do(ctx, "POST", "/v1/account/login", map[string]bool{"open_browser": true}, nil))
	announced := readPlan()
	for _, key := range []string{"plan_id", "generated_at", "partial", "companies"} {
		if _, ok := announced[key]; !ok {
			t.Fatalf("event missing %q: %s", key, announced)
		}
	}
	if len(e.Companies()[0].Projects) != 0 {
		t.Fatal("login applied the plan")
	}
	var plan struct {
		ID        string `json:"plan_id"`
		Companies []map[string]json.RawMessage
	}
	must(t, c.Do(ctx, "GET", path+"?company=lumen", nil, &plan))
	if plan.ID == "" || len(plan.Companies) != 1 {
		t.Fatalf("plan: %+v", plan)
	}
	for _, key := range []string{"slug", "name", "base", "matched", "layout", "missing", "conflicts"} {
		if _, ok := plan.Companies[0][key]; !ok {
			t.Fatalf("company missing %q", key)
		}
	}
	var result map[string]json.RawMessage
	apply := func(id string) error {
		return c.Do(ctx, "POST", "/v1/onboard/apply", map[string]any{"plan_id": id, "accept": []string{}, "layout": map[string]string{"lumen": "keep"}, "clone": []string{}}, &result)
	}
	must(t, apply(plan.ID))
	for _, key := range []string{"applied", "moved", "cloned", "failed"} {
		if string(result[key]) != "[]" {
			t.Fatalf("result %q: %s", key, result[key])
		}
	}
	sessionError(t, apply("unknown"), 404, "not_found")
	sessionError(t, c.Do(ctx, "GET", path+"?company=missing", nil, nil), 404, "not_found")
	must(t, c.Do(ctx, "GET", path, nil, &plan))
	site.Lock(func() {
		site.Projects["lumen"] = []map[string]any{{"id": "new", "repos": []string{"github.com/org/new"}}}
	})
	sessionError(t, apply(plan.ID), 409, "plan_stale")
	site.Lock(func() { site.Names["second"] = "Second"; site.Members[acc] = []string{"lumen", "second"} })
	must(t, c.Do(ctx, "POST", "/v1/sync", nil, nil))
	if got := string(readPlan()["companies"]); !strings.Contains(got, `"slug":"second"`) {
		t.Fatalf("company-added event: %s", got)
	}
}

func TestOnboardScanRootsEndpoint(t *testing.T) {
	c, _, _, layout := start(t)
	root := t.TempDir()
	canonical, err := filepath.EvalSymlinks(root)
	must(t, err)
	ctx := context.Background()
	path := "/v1/onboard/scan-roots"
	var result struct {
		Roots []string `json:"roots"`
	}
	if err := c.Do(ctx, "PUT", path, map[string][]string{"roots": {"relative"}}, &result); err == nil {
		t.Fatal("relative root accepted")
	}
	must(t, c.Do(ctx, "PUT", path, map[string][]string{"roots": {root}}, &result))
	if len(result.Roots) != 1 || result.Roots[0] != canonical {
		t.Fatalf("roots: %v", result.Roots)
	}
	if err := c.Do(ctx, "GET", path, nil, &result); err != nil || len(result.Roots) != 1 || result.Roots[0] != canonical {
		t.Fatalf("get roots: %v %v", result.Roots, err)
	}
	if data, err := os.ReadFile(layout.StateFile()); err != nil || !strings.Contains(string(data), `"scan_roots"`) {
		t.Fatalf("roots not persisted: %v", err)
	}
}

func TestOnboardDryRunDenialLeavesFilesUntouched(t *testing.T) {
	c, _, hub, layout := start(t)
	signInMappedSession(t, c, t.TempDir())
	snapshot := func() map[string]string {
		t.Helper()
		files := map[string]string{}
		if err := filepath.WalkDir(layout.Root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type().IsRegular() {
				b, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				files[path] = string(b)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return files
	}
	old := snapshot()
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) })
	})
	if err := c.Do(context.Background(), "GET", "/v1/onboard/plan?dry_run=true", nil, nil); err == nil {
		t.Fatal("catalog denial was hidden")
	}
	// The denial path queues device removal on the engine's worker.
	// lint:testclock nothing may happen meanwhile
	time.Sleep(250 * time.Millisecond)
	if got := snapshot(); !reflect.DeepEqual(got, old) {
		t.Fatal("dry-run altered the filesystem or persisted state")
	}
}
