//go:build testing

package megamind_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

const customersPath = "/companies/omni/customers"

func newCustomers(t *testing.T) *omniTestAPI {
	t.Helper()
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	setMember(t, a, a.user, "owner", true)
	return a
}

func customersPost(a *omniTestAPI, token string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "https://mainframe.example"+customersPath, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	a.mux.ServeHTTP(w, r)
	return w
}

func acme() url.Values {
	return url.Values{"action": {"save"}, "name": {"Acme"}, "stage": {"active"}, "monthly": {"4000"}, "project": {"mainframe"},
		"next_step": {"Send the invoice"}, "next_on": {"2027-01-04"}, "note": {"Due on day 10"}}
}

func TestCustomersPageIsForOwners(t *testing.T) {
	a := newCustomers(t)
	credential, _ := a.enroll(t)
	w := a.request("GET", customersPath, "", nil)
	require.Equal(t, 303, w.Code)
	require.Equal(t, "/login?next="+url.QueryEscape(customersPath), w.Header().Get("Location"))
	require.Equal(t, 303, customersPost(a, a.token, acme()).Code)
	_, member, _ := omniChatPartner(t, a, "bob@example.com", "bob", "Bob laptop")
	for token, codes := range map[string][2]int{member: {403, 403}, credential: {303, 401}} {
		w = a.request("GET", customersPath, token, nil)
		require.Equal(t, codes[0], w.Code)
		require.NotContains(t, w.Body.String(), "Acme")
		require.Equal(t, codes[1], customersPost(a, token, acme()).Code)
	}
	w = a.request("GET", customersPath, a.token, nil)
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Header().Get("Content-Security-Policy"), "default-src 'none'")
	require.Contains(t, w.Body.String(), "Acme")
}

func TestCustomersPageSavesAndAddsUp(t *testing.T) {
	a := newCustomers(t)
	page := func(query string) string {
		w := a.request("GET", customersPath+query, a.token, nil)
		require.Equal(t, 200, w.Code, w.Body.String())
		return w.Body.String()
	}
	save := func(code int, form url.Values) string {
		w := customersPost(a, a.token, form)
		require.Equal(t, code, w.Code, w.Body.String())
		return w.Body.String()
	}
	require.Contains(t, page(""), "Nenhum cliente ainda")
	save(303, acme())
	save(303, url.Values{"action": {"save"}, "name": {"Beta"}, "stage": {"active"}})
	save(303, url.Values{"action": {"save"}, "name": {"Lead"}, "stage": {"proposal"}, "monthly": {"3500"}})
	body := page("")
	for _, text := range []string{"<strong>R$ 4.000</strong> · 1 sem valor definido", "R$ 3.500 por mês", "04/01/2027: Send the invoice", "Projetos: ", "Sem valor", "Ativo (2)", "Proposta (1)"} {
		require.Contains(t, body, text)
	}
	require.NotContains(t, body, `value="mainframe"`, "a project of another customer")

	// What was typed stays when it is refused, and nothing is written.
	bad := acme()
	bad.Set("name", "Gamma")
	require.Contains(t, save(400, bad), "Um projeto só pode ser de um cliente")
	bad.Del("project")
	bad.Set("monthly", "4 mil")
	refused := save(400, bad)
	require.Contains(t, refused, `value="4 mil"`)
	require.Contains(t, refused, `value="Gamma"`)
	bad.Set("monthly", "-1")
	save(400, bad)
	bad.Set("monthly", "")
	bad.Set("next_on", "2027-02-30")
	save(400, bad)
	bad.Set("next_on", "")
	bad.Set("name", "ACME")
	save(400, bad)
	bad.Set("name", "Gamma")
	bad.Set("stage", "won")
	save(400, bad)
	require.Equal(t, 3, countRows(t, a, "SELECT count(*) FROM customers"))

	// Change, rename and take the value away.
	editor := page("?name=acme")
	require.Contains(t, editor, `value="mainframe" checked`)
	require.Contains(t, editor, "Due on day 10")
	var updated string
	require.NoError(t, a.app.DB().NewQuery("SELECT updated FROM customers WHERE name='Acme'").Row(&updated))
	edit := acme()
	edit.Set("was", "Acme")
	edit.Set("updated", updated)
	edit.Set("name", "Acme <b>Brasil</b>")
	edit.Set("monthly", "")
	save(303, edit)
	body = page("")
	require.Contains(t, body, "Acme &lt;b&gt;Brasil&lt;/b&gt;")
	require.Contains(t, body, "<strong>R$ 0</strong> · 2 sem valor definido")
	require.Equal(t, 3, countRows(t, a, "SELECT count(*) FROM customers"))
	require.Contains(t, page("?name="+url.QueryEscape("Acme <b>Brasil</b>")), "Editar Acme &lt;b&gt;")

	// A form older than the last change writes nothing.
	edit.Set("was", "Acme <b>Brasil</b>")
	for _, action := range []string{"save", "remove"} {
		edit.Set("action", action)
		require.Contains(t, save(400, edit), "mudou enquanto você editava")
	}
	require.NoError(t, a.app.DB().NewQuery("SELECT updated FROM customers WHERE name LIKE 'Acme%'").Row(&updated))
	edit.Set("updated", updated)
	save(303, edit)
	require.Equal(t, 2, countRows(t, a, "SELECT count(*) FROM customers"))
}

// The tool is for the personal agents of an owner: a session of a computer,
// where other people's words arrive, never reads the values.
func TestCustomersTool(t *testing.T) {
	a := newCustomers(t)
	ctx := context.Background()
	credential, _ := a.enroll(t)
	other, _, _ := omniChatPartner(t, a, "bob@example.com", "bob", "Bob laptop")
	owner := megamind.Connection{ID: "fixture-customers-owner", Account: megamind.AccountForTest(a.app, a.user.Id), Client: "Duet"}
	member := megamind.Connection{ID: "fixture-customers-member", Account: megamind.AccountForTest(a.app, other.Id), Client: "Duet"}
	listed := func(conn megamind.Connection) bool {
		tools, err := a.app.Tools(ctx, conn)
		require.NoError(t, err)
		for _, tool := range tools {
			if tool["name"] == "customers" {
				return true
			}
		}
		return false
	}
	call := func(args map[string]any) map[string]any {
		text, err := a.app.Call(ctx, owner, "customers", args)
		require.NoError(t, err)
		out := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(text), &out), text)
		return out
	}
	refused := func(args map[string]any) {
		t.Helper()
		_, err := a.app.Call(ctx, owner, "customers", args)
		failureCode(t, err, "invalid_request")
	}
	require.True(t, listed(owner))
	require.False(t, listed(member))
	_, err := a.app.Call(ctx, member, "customers", nil)
	failureCode(t, err, "unsupported_feature")
	tools, err := json.Marshal(a.hubCall(t, credential, "", "tools/list", map[string]any{}))
	require.NoError(t, err)
	require.Contains(t, string(tools), `"name":"post_note"`)
	require.NotContains(t, string(tools), "customers")
	require.Equal(t, "unsupported_feature", a.toolError(t, credential, "customers", map[string]any{}))

	require.Empty(t, call(nil)["customers"])
	refused(map[string]any{"name": "Acme"}) // no such customer, and no stage
	refused(map[string]any{"stage": "active"})
	refused(map[string]any{"name": "Acme", "stage": "active", "projects": []any{"no-such-project"}})
	refused(map[string]any{"name": "Acme", "stage": "active", "monthly_brl": 1.5})
	call(map[string]any{"name": "Acme", "stage": "proposal", "monthly_brl": 2000, "projects": []any{"mainframe"}, "note": "From a call"})
	require.EqualValues(t, 0, call(nil)["mrr_brl"])
	refused(map[string]any{"name": "Beta", "stage": "active", "projects": []any{"mainframe"}})

	// Only what it passes changes.
	out := call(map[string]any{"name": "acme", "stage": "active", "note": ""})
	require.EqualValues(t, 2000, out["mrr_brl"])
	require.EqualValues(t, 1, out["active"])
	one := out["customers"].([]any)[0].(map[string]any)
	require.Equal(t, "Acme", one["name"])
	require.Equal(t, []any{"mainframe"}, one["projects"])
	require.Nil(t, one["note"])
	call(map[string]any{"name": "Beta", "stage": "contact"})
	require.Len(t, call(nil)["customers"], 2)

	setMember(t, a, a.user, "creator", true)
	require.False(t, listed(owner))
}
