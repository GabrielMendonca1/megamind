package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDownloadAvailability(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("APP_RELEASES_DIR", dir)
	p := filepath.Join(dir, "app", "1.2.3")
	if err := os.MkdirAll(p, 0755); err != nil {
		t.Fatal(err)
	}
	page := func() string {
		w := httptest.NewRecorder()
		serveDownload(w, httptest.NewRequest("GET", "/baixar", nil))
		return w.Body.String()
	}
	if s := page(); strings.Contains(s, "/app-releases/") || strings.Contains(s, "/baixar/completo/") || !strings.Contains(s, "/baixar/terminal/") {
		t.Fatal("without desktop release, only independent options should be available")
	}
	for name, data := range map[string]string{"app/latest.json": `{"version":"1.2.3","targets":{"windows-x86_64":{}}}`, "app/1.2.3/herdr-app-windows-x86_64.tar.gz": "binary", "app/1.2.3/install.ps1": "script"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	s := page()
	if !strings.Contains(s, "/app-releases/app/1.2.3/install.ps1") || strings.Contains(s, "Megamind.dmg") {
		t.Fatal(s)
	}
}
