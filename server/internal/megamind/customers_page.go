package megamind

import (
	"bytes"
	_ "embed"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

//go:embed customers_page.html
var customersPageHTML string

var customersPage = template.Must(template.New("customers").Funcs(template.FuncMap{"reais": reais, "dia": dia}).Parse(customersPageHTML))

var customerStageNames = map[string]string{"active": "Ativo", "proposal": "Proposta", "meeting": "Reunião", "contact": "Contato", "stopped": "Parado"}

var customersPageErrors = map[string]string{
	"name":        "O nome precisa ter até 120 letras e não pode ser o de outro cliente.",
	"stage":       "Escolha uma etapa.",
	"monthly_brl": "O valor mensal é em reais, sem centavos. Deixe em branco se ninguém definiu.",
	"projects":    "Um projeto só pode ser de um cliente. Tire-o do outro primeiro.",
	"next_on":     "Confira a data do próximo passo.",
	"next_step":   "O próximo passo ficou longo demais.",
	"note":        "A observação ficou longa demais.",
	"updated":     "Este cliente mudou enquanto você editava. Abra de novo para não apagar a mudança.",
}

// reais writes whole reais: 4000 is "R$ 4.000".
func reais(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "." + s[i:]
	}
	return "R$ " + s
}

// dia writes a stored date as people here do.
func dia(s string) string {
	if len(s) < 10 {
		return ""
	}
	return s[8:10] + "/" + s[5:7] + "/" + s[:4]
}

func registerCustomers(app core.App, root *router.Router[*core.RequestEvent]) {
	page := "/companies/" + Tenant(app) + "/customers"
	root.GET(page, customersPageRoute)
	root.POST(page, customersPageRoute)
}

type customersPageData struct {
	Name, Slug, Account, Error string
	MRR, Unknown, Proposed     int
	Groups                     []customerGroup
	Edit                       customerEditor
}

type customerGroup struct {
	Stage, Name string
	Customers   []customer
}

type customerEditor struct {
	customer
	Was, MonthlyText string
	Stages           []customerChoice
	Choices          []customerChoice
}

type customerChoice struct {
	ID, Label string
	On        bool
}

// customersPageRoute shows the customers to the owners of the company. With
// ?name= the form changes that one; without, it adds one.
func customersPageRoute(e *core.RequestEvent) error {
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
	if !memberIsOwner(e.App, user) {
		return omniError(e, "forbidden")
	}
	view := &customersPageData{Name: Name(e.App), Slug: Tenant(e.App), Account: user.Email()}
	status := http.StatusOK
	if e.Request.Method == http.MethodPost {
		form, ok := customersPageForm(e)
		if !ok {
			return omniError(e, "invalid_request")
		}
		c, monthlyOK := customerFromForm(form)
		err := e.App.RunInTransaction(func(tx core.App) error {
			if f := customersPageWrite(e, tx, user, form, c, monthlyOK); f != nil {
				return f
			}
			return nil
		})
		if err == nil {
			return e.Redirect(http.StatusSeeOther, e.Request.URL.Path)
		}
		f = omniFail("upstream_unavailable")
		_ = errors.As(err, &f)
		if f.Field == "" && f.Code != "secret_detected" {
			return omniWriteError(e, f)
		}
		status, view.Error = f.Status(), customersPageErrors[f.Field]
		if view.Error == "" {
			view.Error = "Tire a senha ou a chave do texto."
		}
		view.Edit = customerEditor{customer: c, Was: form.Get("was"), MonthlyText: form.Get("monthly")}
	} else if name := e.Request.URL.Query().Get("name"); name != "" {
		c, err := customerFind(e.App, name)
		if err != nil {
			return omniError(e, "upstream_unavailable")
		}
		if c != nil {
			view.Edit = customerEditor{customer: *c, Was: c.Name}
			if c.Monthly != nil {
				view.Edit.MonthlyText = strconv.Itoa(*c.Monthly)
			}
		}
	}
	if err := view.fill(e.App); err != nil {
		return omniError(e, "upstream_unavailable")
	}
	var out bytes.Buffer
	if err := customersPage.Execute(&out, view); err != nil {
		return err
	}
	e.Response.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	return e.HTML(status, out.String())
}

// customersPageForm reads a form in which only project may come more than once.
func customersPageForm(e *core.RequestEvent) (url.Values, bool) {
	e.Request.Body = http.MaxBytesReader(e.Response, e.Request.Body, 100<<10)
	if !omniOAuthMedia(e, "application/x-www-form-urlencoded") || e.Request.ParseForm() != nil {
		return nil, false
	}
	for key, values := range e.Request.PostForm {
		for i, v := range values {
			if i > 0 && key != "project" || !utf8.ValidString(v) {
				return nil, false
			}
			values[i] = strings.ReplaceAll(v, "\r\n", "\n")
		}
	}
	return e.Request.PostForm, true
}

func customerFromForm(form url.Values) (c customer, monthlyOK bool) {
	c = customer{Name: form.Get("name"), Stage: form.Get("stage"), Projects: form["project"],
		NextStep: form.Get("next_step"), NextOn: form.Get("next_on"), Note: form.Get("note"), Updated: form.Get("updated")}
	text := strings.TrimSpace(form.Get("monthly"))
	if text == "" {
		return c, true
	}
	n, err := strconv.Atoi(text)
	c.Monthly = &n
	return c, err == nil
}

func customersPageWrite(e *core.RequestEvent, tx core.App, user *core.Record, form url.Values, c customer, monthlyOK bool) *omniFailure {
	if f := checkBrowserWrite(e, tx, user); f != nil {
		return f
	}
	if !memberIsOwner(tx, user) {
		return omniFail("forbidden")
	}
	was := form.Get("was")
	if was != "" {
		// A personal agent changes customers too: an old form never undoes that.
		if old, err := customerFind(tx, was); err != nil {
			return omniFail("upstream_unavailable")
		} else if old == nil || old.Updated != c.Updated {
			return boardInvalid("updated", "the customer as it is now")
		}
	}
	switch form.Get("action") {
	case "save":
		if !monthlyOK {
			return boardInvalid("monthly_brl", "whole reais a month")
		}
		return customerSave(tx, user, was, c, time.Now())
	case "remove":
		if was != "" && customerRemove(tx, was) == nil {
			return nil
		}
	}
	return omniFail("invalid_request")
}

func (v *customersPageData) fill(app core.App) error {
	all, err := customersAll(app)
	if err != nil {
		return err
	}
	v.MRR, _, v.Unknown = customersMonthly(all, "active")
	v.Proposed, _, _ = customersMonthly(all, "proposal")
	projects, err := app.FindRecordsByFilter("mm_projects", "private_owner = ''", "title", 0, 0)
	if err != nil {
		return err
	}
	titles, taken := map[string]string{}, map[string]bool{}
	for _, p := range projects {
		titles[p.GetString("key")] = p.GetString("title")
	}
	for _, stage := range customerStages {
		g := customerGroup{Stage: stage, Name: customerStageNames[stage]}
		for _, c := range all {
			if c.Stage != stage {
				continue
			}
			for i, p := range c.Projects {
				taken[p] = taken[p] || c.Name != v.Edit.Was
				if titles[p] != "" {
					c.Projects[i] = titles[p]
				}
			}
			g.Customers = append(g.Customers, c)
		}
		if len(g.Customers) > 0 {
			v.Groups = append(v.Groups, g)
		}
		v.Edit.Stages = append(v.Edit.Stages, customerChoice{stage, g.Name, stage == v.Edit.Stage})
	}
	for _, p := range projects {
		id := p.GetString("key")
		on := slices.Contains(v.Edit.Projects, id)
		if on || !taken[id] && !p.GetBool("hidden") {
			v.Edit.Choices = append(v.Edit.Choices, customerChoice{id, titles[id], on})
		}
	}
	return nil
}
