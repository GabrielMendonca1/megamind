package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuotaCLI(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"google":{"type":"api_key","key":"fixture-secret"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run([]string{"quota"}, &out); err != nil || !strings.Contains(out.String(), "google") || strings.Contains(out.String(), "fixture-secret") {
		t.Fatalf("bad listing: %v", err)
	}
	for _, id := range []string{"google", "openai-codex"} {
		out.Reset()
		err := run([]string{"quota", "--json", "--check", id}, &out)
		if !errors.Is(err, errNotReady) || !json.Valid(out.Bytes()) || !strings.Contains(out.String(), `"state": "unknown"`) || strings.Contains(out.String(), "fixture-secret") {
			t.Fatalf("bad check: %v", err)
		}
	}
	for _, args := range [][]string{{"quota", "--check="}, {"quota", "--check", "google", "--check", "other"}, {"quota", "google"}, {"quota", "--check", "../foo"}} {
		if run(args, &out) == nil {
			t.Fatal("accepted invalid check")
		}
	}
}
