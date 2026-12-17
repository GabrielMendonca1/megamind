package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

type downloadView struct {
	Version           string
	Mac, Windows, DMG bool
	Preferred         string
}

func releaseFileReady(name string) bool {
	f, info, closeFile := openAppRelease(name)
	if f == nil {
		return false
	}
	defer closeFile()
	return info.Size() > 0
}

func availableDownloads() downloadView {
	var view downloadView
	f, info, closeFile := openAppRelease("app/latest.json")
	if f != nil {
		defer closeFile()
		var doc struct {
			Version string
			Targets map[string]json.RawMessage
		}
		raw, err := io.ReadAll(io.LimitReader(f, 65537))
		if info.Size() <= 65536 && len(raw) <= 65536 && err == nil && json.Unmarshal(raw, &doc) == nil && mmVersion.MatchString(doc.Version) {
			view.Version = doc.Version
			prefix := "app/" + doc.Version + "/"
			ready := func(platform string) bool {
				return len(doc.Targets[platform]) > 0 && releaseFileReady(prefix+"herdr-app-"+platform+".tar.gz")
			}
			view.Windows = ready("windows-x86_64") && releaseFileReady(prefix+"install.ps1")
			view.Mac = ready("macos-aarch64") && releaseFileReady(prefix+"install.sh")
			view.DMG = ready("macos-aarch64") && releaseFileReady(prefix+"Megamind.dmg")
		}
	}
	return view
}

func serveDownload(w http.ResponseWriter, r *http.Request) {
	v := availableDownloads()
	switch {
	case strings.Contains(r.UserAgent(), "Windows NT") && !strings.Contains(r.UserAgent(), "ARM"):
		v.Preferred = "windows"
	case strings.Contains(r.UserAgent(), "Macintosh"):
		v.Preferred = "mac"
	}
	w.Header().Add("Vary", "User-Agent")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method != "HEAD" {
		render(w, "download", v)
	}
}
