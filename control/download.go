package main

import (
	"encoding/json"
	"html/template"
	"io"
	"net/http"
)

var downloadPage = template.Must(template.New("baixar").Parse(`<!doctype html><html lang="pt-BR"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Baixar o Megamind</title><main><h1>Baixar o Megamind</h1><p>Aplicativo desktop para os sócios.{{if .Version}} Versão: {{.Version}}.{{end}}</p><h2>Windows x64</h2>{{if .Windows}}<p><a download="install.ps1" href="/app-releases/app/{{.Version}}/install.ps1">Baixar instalador PowerShell</a>. Salve o arquivo, confira a origem e execute pelo PowerShell como usuário normal. Se a política da empresa impedir a execução, procure o administrador.</p>{{else}}<p>Instalador ainda não disponível.</p>{{end}}<h2>Mac com Apple Silicon</h2>{{if .DMG}}<p><a href="/app-releases/app/{{.Version}}/Megamind.dmg" download>Baixar Megamind.dmg</a>. Abra o arquivo e arraste o Megamind para Aplicativos.</p>{{else if .Mac}}<p><a href="/app-releases/app/{{.Version}}/install.sh" download="install.sh">Baixar instalador para Terminal</a>. Confira o arquivo e execute com Bash.</p>{{else}}<p>Instalador ainda não disponível.</p>{{end}}</main></html>`))

func releaseFileReady(name string) bool {
	f, info, closeFile := openAppRelease(name)
	if f == nil {
		return false
	}
	defer closeFile()
	return info.Size() > 0
}

func serveDownload(w http.ResponseWriter, r *http.Request) {
	var view struct {
		Version           string
		Mac, Windows, DMG bool
	}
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
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != "HEAD" {
		_ = downloadPage.Execute(w, view)
	}
}
