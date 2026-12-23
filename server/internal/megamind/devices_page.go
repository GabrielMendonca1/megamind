package megamind

import (
	"bytes"
	_ "embed"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

//go:embed devices_page.html
var devicesPageHTML string

var devicesPage = template.Must(template.New("devices").Parse(devicesPageHTML))

var devicesPageErrors = map[string]string{
	"invalid_request": "O código tem 12 números e letras, sem I, L, O e U.",
	"not_found":       "Nenhum computador espera com este código. Confira o código ou comece de novo no computador.",
	"conflict":        "Este pedido já foi respondido ou expirou.",
	"rate_limited":    "Muitas tentativas. Aguarde um minuto.",
	"forbidden":       "Você não pode fazer isso.",
}

// page is /companies/<slug>/devices: the person's computers in this company,
// and the approval of a computer that shows a code.
func (d *omniDevices) page(e *core.RequestEvent) error {
	if !Secure(e.Request) {
		return omniError(e, "forbidden")
	}
	user, f := omniBrowserUser(e)
	if f != nil && f.Code == "unauthenticated" && e.Request.Method == http.MethodGet {
		return e.Redirect(http.StatusSeeOther, "/login?next="+url.QueryEscape(e.Request.URL.RequestURI()))
	}
	if f != nil {
		return omniWriteError(e, f)
	}
	view := map[string]any{"Name": Name(e.App), "Slug": Tenant(e.App), "Account": user.Email(), "Owner": memberIsOwner(e.App, user)}
	status := http.StatusOK
	// A link may carry the code: the page then starts at the check. Nothing is
	// approved without the button.
	action, code, form := "", e.Request.URL.Query().Get("code"), url.Values{}
	if e.Request.Method == http.MethodPost {
		var ok bool
		if form, ok = omniOAuthForm(e); !ok {
			return omniError(e, "invalid_request")
		}
		action, code = form.Get("action"), form.Get("code")
	} else if code != "" {
		action = "inspect"
	}
	if e.Request.Method == http.MethodPost || action != "" {
		var err error
		switch action {
		case "revoke":
			err = revokeDevice(e, user, form.Get("device"))
		case "inspect", "approve", "deny":
			if !d.approvalRate(e, user) {
				err = omniFail("rate_limited")
				break
			}
			var step map[string]any
			step, err = enrollmentStep(e, user, action, code)
			if action == "inspect" && err == nil {
				view["Waiting"], view["Code"] = step, code
			}
		default:
			err = omniFail("invalid_request")
		}
		if err == nil && action != "inspect" {
			return e.Redirect(http.StatusSeeOther, e.Request.URL.Path)
		}
		if err != nil {
			f := omniFail("upstream_unavailable")
			_ = errors.As(err, &f)
			status, view["Error"] = f.Status(), devicesPageErrors[f.Code]
			if view["Error"] == "" {
				view["Error"] = "Não foi possível concluir. Tente de novo."
			}
		}
	}
	devices, err := devicesOf(e.App, user)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	live, err := devicesSessions(e.App, user)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	for _, d := range devices {
		d["sessions"] = live[d["id"].(string)]
		d["owner"] = ""
		if d["owner_id"] != user.Id {
			if owner, err := e.App.FindRecordById("users", d["owner_id"].(string)); err == nil {
				d["owner"] = owner.Email()
			}
		}
	}
	view["Devices"] = devices
	var out bytes.Buffer
	if err := devicesPage.Execute(&out, view); err != nil {
		return err
	}
	e.Response.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	return e.HTML(status, out.String())
}

type deviceSession struct {
	Label, Harness string
	Active         bool
}

var harnessNames = map[string]string{"pi": "Pi", "claude-code": "Claude Code", "codex": "Codex"}

// devicesSessions are the user's own sessions of the last hour, by computer.
// An owner of the company sees everybody's computers, never their sessions.
func devicesSessions(app core.App, user *core.Record) (map[string][]deviceSession, error) {
	now := time.Now()
	agents, err := app.FindRecordsByFilter("mm_agents", "owner={:owner} && last_seen>={:since}", "-last_seen", 500, 0,
		dbx.Params{"owner": user.Id, "since": omniDate(now.Add(-time.Hour))})
	if err != nil {
		return nil, err
	}
	out := map[string][]deviceSession{}
	for _, a := range agents {
		s := deviceSession{Label: a.GetString("label"), Harness: harnessNames[a.GetString("harness")], Active: now.Sub(a.GetDateTime("last_seen").Time()) <= omniActiveWindow}
		if s.Label == "" {
			s.Label = a.GetString("session_id")[:min(8, len(a.GetString("session_id")))]
		}
		if s.Harness == "" {
			s.Harness = a.GetString("harness")
		}
		out[a.GetString("device")] = append(out[a.GetString("device")], s)
	}
	return out, nil
}
