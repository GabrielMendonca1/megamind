package main

import (
	"net/http"
	"strings"
)

type downloadView struct {
	Version                  string
	Mac, Windows, DMG        bool
	MacScript, WindowsScript bool
	Preferred                string
	NativeMac, NativeWindows string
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
	// A full setup embeds the verified Desktop package, not the older
	// standalone bootstrap. Never advertise a link its own handler rejects.
	win, wok := desktopRelease("", setupPlatform["ps1"])
	mac, mok := desktopRelease("", setupPlatform["sh"])
	if wok && mok && win.Version != mac.Version {
		return view
	} // feed switched during this request
	view.Windows, view.Mac = wok, mok
	if wok {
		view.Version = win.Version
	} else if mok {
		view.Version = mac.Version
	} else {
		return view
	}
	prefix := "app/" + view.Version + "/"
	view.WindowsScript = wok && releaseFileReady(prefix+"install.ps1")
	view.MacScript = mok && releaseFileReady(prefix+"install.sh")
	view.DMG = mok && releaseFileReady(prefix+"Megamind.dmg")
	return view
}

func serveDownloadPage(w http.ResponseWriter, r *http.Request, v downloadView) {
	ua := strings.ToLower(r.UserAgent())
	switch {
	case strings.Contains(ua, "mobile"), strings.Contains(ua, "android"), strings.Contains(ua, "ipad"), strings.Contains(ua, "iphone"):
		v.Preferred = "mobile"
	case strings.Contains(ua, "windows nt") && !strings.Contains(ua, "arm") && !strings.Contains(ua, "win32; x86"):
		v.Preferred = "windows"
	case strings.Contains(ua, "macintosh"):
		v.Preferred = "mac"
	}
	w.Header().Add("Vary", "User-Agent")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method != "HEAD" {
		render(w, "download", v)
	}
}
