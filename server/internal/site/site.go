// Package site serves the hub's browser pages: sign-in, password reset,
// devices and device approval. They are html/template pages with one script
// and one stylesheet embedded in the binary; there is no build step.
//
// The pages talk to the hub with fetch: PocketBase auth endpoints for
// sign-in and the Megamind API for devices. The session lives in
// localStorage["pocketbase_auth"] as {token, record}, the same key the OIDC
// completion page and the OAuth consent page use.
package site

import (
	"bytes"
	"embed"
	"html/template"
	"io/fs"
	"net/http"
	"path"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/pocketbase/core"
)

// CSP is the Content-Security-Policy of every page and static file. Pages
// carry no inline script or style. manifest-src lets the browser read the
// web app manifest, which default-src 'none' would block.
const CSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; manifest-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// StaticFS holds the files served under /static/ (without the "static" prefix).
var StaticFS, _ = fs.Sub(staticFS, "static")

var pages = template.Must(template.ParseFS(templateFS, "templates/*.html"))

type pageData struct {
	Page      string // template name, also read by app.js
	Title     string
	Name      string
	APIPrefix string
	Version   string
	LoginURL  string // "Entrar com Megamind", empty without a directory
	EmailCode bool   // e-mail code sign-in (request-otp / auth-with-otp)
	Password  bool   // password sign-in and reset
	Nav       bool   // signed-in navigation
}

// Register adds the pages and their static files to the router. Every path
// is explicit: unknown paths keep PocketBase's 404 and no API route is
// shadowed.
func Register(se *core.ServeEvent) {
	se.Router.GET("/{$}", render("signin", ""))
	se.Router.GET("/forgot-password", render("forgot", ""))
	se.Router.GET("/reset-password/{token}", render("reset", "Redefinir senha"))
	se.Router.GET("/devices", render("devices", "Dispositivos"))
	se.Router.GET("/devices/approve", render("approve", "Autorizar dispositivo"))
	for file, contentType := range map[string]string{
		"app.js":  "text/javascript; charset=utf-8",
		"app.css": "text/css; charset=utf-8",
	} {
		se.Router.GET("/static/"+file, serveStatic(file, contentType, "no-cache"))
	}
	// Tenant icons and manifest, at the paths installed apps already know.
	for file, contentType := range map[string]string{
		"icon.svg":      "image/svg+xml",
		"icon.png":      "image/png",
		"manifest.json": "application/manifest+json",
	} {
		se.Router.GET("/static/"+file, serveStatic(path.Join("brand", Brand(), file), contentType, "no-store"))
	}
}

// Brand is the directory of the tenant's icons: ARCA has its own, every
// other tenant uses the Omni set.
func Brand() string {
	if megamind.Tenant() == "arca" {
		return "arca"
	}
	return "omni"
}

func securityHeaders(e *core.RequestEvent) {
	h := e.Response.Header()
	h.Set("Content-Security-Policy", CSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
}

func render(name, title string) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		data := pageData{
			Page:      name,
			Name:      megamind.Name(),
			APIPrefix: megamind.APIPrefix(),
			Version:   megamind.Version(),
			LoginURL:  megamind.DirectoryLoginURL(),
			Nav:       name == "devices" || name == "approve",
		}
		data.Title = data.Name
		if title != "" {
			data.Title = title + " | " + data.Name
		}
		if users, err := e.App.FindCachedCollectionByNameOrId("users"); err == nil {
			data.Password = users.PasswordAuth.Enabled
			data.EmailCode = users.OTP.Enabled && megamind.EmailCodeLoginEnabled()
		}
		var out bytes.Buffer
		if err := pages.ExecuteTemplate(&out, name, data); err != nil {
			return e.InternalServerError("", err)
		}
		securityHeaders(e)
		e.Response.Header().Set("Cache-Control", "no-store")
		return e.HTML(http.StatusOK, out.String())
	}
}

func serveStatic(file, contentType, cache string) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		content, err := fs.ReadFile(StaticFS, file)
		if err != nil {
			return e.NotFoundError("", err)
		}
		securityHeaders(e)
		e.Response.Header().Set("Cache-Control", cache)
		return e.Blob(http.StatusOK, contentType, content)
	}
}
