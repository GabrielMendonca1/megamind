package main

import (
	"bytes"
	"embed"
	"encoding/base64"
	"html/template"
	"log"
	"net/http"
	"strings"
	"time"
)

// The broker's browser pages (connector link, errors) use the server's look.
// web/site holds verbatim copies of server/internal/account/web files (web/sync.sh refreshes
// them; TestWebMatchesSite fails when they drift): the broker is its own Go
// module and go:embed cannot reach ../server.
//
//go:embed web/site/layout.html web/site/assets/* web/vinculo.html web/vinculo.css
var webFiles embed.FS

var pages = loadPages()

func webAsset(name string) []byte {
	data, err := webFiles.ReadFile("web/site/assets/" + name)
	if err != nil {
		panic(err)
	}
	return data
}

func dataURL(name string) string {
	kind := "image/svg+xml"
	if strings.HasSuffix(name, ".png") {
		kind = "image/png"
	}
	return "data:" + kind + ";base64," + base64.StdEncoding.EncodeToString(webAsset(name))
}

func loadPages() *template.Template {
	site := string(webAsset("site.css"))
	if strings.Count(site, "url(") != 1 || !strings.Contains(site, "url(grain.png)") {
		panic("site.css: unexpected url(); embed it in broker/page.go")
	}
	own, err := webFiles.ReadFile("web/vinculo.css")
	if err != nil {
		panic(err)
	}
	css := template.CSS(strings.Replace(site, "url(grain.png)", "url("+dataURL("grain.png")+")", 1) + "\n" + string(own))
	urls := map[string]string{}
	for _, name := range []string{"between.svg", "fila.svg", "fila-branca.svg", "omni.svg", "arca.svg"} {
		urls[name] = dataURL(name)
	}
	asset := func(name string) string {
		u, ok := urls[name]
		if !ok {
			panic("unknown asset " + name)
		}
		return u
	}
	return template.Must(template.New("").Funcs(template.FuncMap{
		"css":    func() template.CSS { return css },
		"asset":  func(name string) template.URL { return template.URL(asset(name)) },
		"srcset": func(name string) template.Srcset { return template.Srcset(asset(name)) },
	}).ParseFS(webFiles, "web/site/layout.html", "web/vinculo.html"))
}

// pageFrame is what every broker page carries.
type pageFrame struct {
	Title, Heading, Nonce, Site string
}

// pageCSP: the inline stylesheet under a fresh nonce and data: artwork; no
// scripts, no external loads, no framing.
func pageCSP(nonce string) string {
	return "default-src 'none'; style-src 'nonce-" + nonce + "'; img-src data:; frame-ancestors 'none'; base-uri 'none'"
}

func (b *broker) frame(title, heading string) pageFrame {
	return pageFrame{Title: title, Heading: heading, Nonce: randomSecret(), Site: b.siteIssuer}
}

func renderPage(w http.ResponseWriter, status int, name, nonce string, data any) {
	var out bytes.Buffer
	if err := pages.ExecuteTemplate(&out, name, data); err != nil {
		log.Printf("page %s: %v", name, err)
		oauthError(w, 500, "server_error")
		return
	}
	w.Header().Set("Content-Security-Policy", pageCSP(nonce))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(out.Bytes())
}

// wantsHTML: a browser navigation (Accept names text/html). OAuth clients and
// scripts keep getting the JSON error they always did.
func wantsHTML(r *http.Request) bool {
	for _, accept := range r.Header.Values("Accept") {
		if strings.Contains(strings.ToLower(accept), "text/html") {
			return true
		}
	}
	return false
}

// browserError answers an error on a route the person's browser opens
// (authorize, the link page, the hub and site callbacks): the same status and
// OAuth error as before, as a page that says what happened and what to do.
func (b *broker) browserError(w http.ResponseWriter, r *http.Request, status int, code, reason string) {
	if !wantsHTML(r) {
		oauthErrorReason(w, status, code, reason)
		return
	}
	log.Printf("oauth %d %s (%s)", status, code, reason)
	p := problemPage{Code: code}
	heading, state, next := problemText(status, code, reason)
	p.pageFrame = b.frame(heading, heading)
	p.State, p.Next = state, next
	renderPage(w, status, "brokerProblem", p.Nonce, p)
}

type problemPage struct {
	pageFrame
	State, Next, Code string
}

const againByAgent = "Volte ao Duet ou ao Claude Code e conecte o Megamind de novo: ele abre um link novo."

func problemText(status int, code, reason string) (heading, state, next string) {
	why := reason[strings.LastIndex(reason, ":")+1:]
	switch {
	case status == http.StatusTooManyRequests:
		return "Muitas tentativas agora", "O Megamind recusou este pedido para se proteger de excesso de tentativas.", "Espere um minuto. " + againByAgent
	case code == "invalid_client":
		return "Adicione o conector de novo", "O registro deste conector no Megamind expirou ou não existe mais.", "No Duet ou no Claude Code, remova o conector Megamind, adicione de novo e conecte."
	}
	switch why {
	case "missing_flow", "expired_flow", "state_expired", "state_not_found":
		return "Este link de vínculo expirou", "Cada link de vínculo vale 15 minutos e só pode ser usado uma vez.", againByAgent
	case "invalid_cookie", "invalid_browser_cookie", "missing_cookie", "cookie_mismatch":
		return "Continue no mesmo navegador", "Este vínculo começou em outro navegador ou janela, ou os cookies deste endereço estão bloqueados.", againByAgent + " Conclua tudo na mesma janela."
	case "csrf_mismatch", "flow_busy", "flow_busy_or_state_mismatch", "invalid_or_linked_company", "unknown_action", "bad_form", "origin_mismatch", "confirm_without_links":
		return "Esta página de vínculo ficou desatualizada", "O pedido não corresponde mais ao vínculo em andamento: outra aba ou um clique repetido.", "Volte com o botão Voltar do navegador, atualize a página e tente de novo. Se o link expirou: " + againByAgent
	}
	if status >= 500 || code == "server_error" || code == "temporarily_unavailable" {
		return "O vínculo não foi concluído", "O Megamind não conseguiu concluir o vínculo agora.", "Espere alguns minutos. " + againByAgent
	}
	return "Pedido de conexão inválido", "O agente abriu o Megamind com um pedido que ele não aceita.", "Remova o conector Megamind no Duet ou no Claude Code e adicione de novo. Se continuar, avise o administrador."
}

// brt: Brasília time for "este pedido vale até"; Brazil keeps no daylight
// saving, and the container has no tzdata.
var brt = time.FixedZone("BRT", -3*60*60)
