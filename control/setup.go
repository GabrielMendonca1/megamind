package main

import (
	"io"
	"net/http"
	"regexp"
	"strings"
)

// Pin both bootstrap files of the same Agent release. Each bootstrap in turn
// verifies the signed manifest and payload. Never execute a moving latest URL.
const agentRelease = "v1.0.3"

var bootstrapHash = map[string]string{
	"ps1": "afc05f7d804bfb92287e571c4e4b1d01f9ff6696f546c5f326c626b7c4894720",
	"sh":  "b1726f793db33ddc7dddafe244aa98db545374d535dffe58e97aacb9302a51fd",
}

// Literal script values come only from validated configuration or release files,
// never the request host, platform parameters, invitation or account.
var scriptOrigin = regexp.MustCompile(`^https://[a-zA-Z0-9.-]+(:[0-9]{1,5})?$`)

func (s *site) setupRoutes(m *http.ServeMux) {
	for _, ext := range []string{"ps1", "sh"} {
		for _, mode := range []string{"completo", "terminal", "agente"} {
			m.HandleFunc("GET /baixar/"+mode+"/megamind."+ext, func(w http.ResponseWriter, r *http.Request) {
				if !scriptOrigin.MatchString(s.issuer) {
					fail(503, "setup_unavailable", "Unsupported installer origin")
				}
				file := "install." + ext
				script, err := webFiles.ReadFile("web/setup/megamind." + ext)
				must(err)
				mm, err := mmInstallers.ReadFile("mm-install/" + file)
				must(err)
				desktop, desktopHash := "", ""
				if mode == "completo" {
					v := availableDownloads()
					if (ext == "sh" && !v.Mac) || (ext == "ps1" && !v.Windows) {
						http.NotFound(w, r)
						return
					}
					name := "app/" + v.Version + "/" + file
					f, info, closeFile := openAppRelease(name)
					if f == nil {
						http.NotFound(w, r)
						return
					}
					defer closeFile()
					data, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
					if err != nil || len(data) == 0 || len(data) > 1<<20 || int64(len(data)) != info.Size() {
						http.NotFound(w, r)
						return
					}
					desktop = s.issuer + "/app-releases/" + name
					desktopHash = hash(string(data))
				}
				body := strings.NewReplacer("@SITE@", s.issuer, "@MODE@", mode, "@MM_SHA@", hash(string(mm)), "@AGENT_TAG@", agentRelease, "@AGENT_SHA@", bootstrapHash[ext], "@DESKTOP@", desktop, "@DESKTOP_SHA@", desktopHash).Replace(string(script))
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.Header().Set("Content-Disposition", `attachment; filename="megamind.`+ext+`"`)
				if r.Method != "HEAD" {
					io.WriteString(w, body)
				}
			})
		}
	}
}
