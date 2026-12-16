package megamind

import (
	"bytes"
	_ "embed"
	"html/template"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

//go:embed omni_oauth_consent.html
var omniOAuthConsentHTML string

var omniOAuthConsent = template.Must(template.New("omniOAuthConsent").Parse(omniOAuthConsentHTML))

type omniOAuthAuthorization struct {
	client                               *core.Record
	redirect, state, challenge, resource string
	requested                            map[string]bool
}

func omniOAuthAuthorizationRequest(e *core.RequestEvent) (a omniOAuthAuthorization, failure string) {
	q, err := url.ParseQuery(e.Request.URL.RawQuery)
	u, urlErr := omniOAuthEndpoints()
	if err != nil || urlErr != nil || len(e.Request.URL.RawQuery) > 8192 || !omniOAuthParams(q) ||
		q.Get("response_type") != "code" || q.Get("state") == "" || len(q.Get("state")) > 1024 ||
		q.Get("code_challenge_method") != "S256" || !omniOAuthValidSecret(q.Get("code_challenge")) {
		return a, "invalid_request"
	}
	if !omniOAuthResourceMatches(q, u.resource) {
		return a, "invalid_target"
	}
	redirect := q.Get("redirect_uri")
	if !omniOAuthRedirectAllowed(redirect) {
		return a, "invalid_request"
	}
	client, err := omniOAuthClient(e.App, q.Get("client_id"))
	var redirects []string
	if err != nil || client.UnmarshalJSONField("redirect_uris", &redirects) != nil || !slices.Contains(redirects, redirect) {
		return a, "invalid_request"
	}
	return omniOAuthAuthorization{client, redirect, q.Get("state"), q.Get("code_challenge"), u.resource, omniOperatorRequested(q.Get("scope"), directoryAccountLogin())}, ""
}

func (o *omniOAuth) authorizePage(e *core.RequestEvent) error {
	if !o.rate.rate(e, []string{"authorize-page:" + omniIP(e)}, []int{60}) {
		return omniOAuthError(e, 429, "temporarily_unavailable")
	}
	a, failure := omniOAuthAuthorizationRequest(e)
	if failure != "" {
		return omniOAuthError(e, 400, failure)
	}
	nonce := omniOAuthSecret()
	h := e.Response.Header()
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+nonce+"'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	callback, _ := url.Parse(a.redirect) // already validated
	var out bytes.Buffer
	scopes := []struct{ Name, Risk string }{}
	for _, scope := range omniOperatorScopes {
		if a.requested[scope.Name] {
			scopes = append(scopes, scope)
		}
	}
	err := omniOAuthConsent.Execute(&out, map[string]any{
		"LoginURL": directoryLoginURL(), "Scopes": scopes, "OwnerRequested": a.requested[omniOwnerScope], "OperatorAvailable": omniOperatorAvailable(),
		"Nonce": nonce, "Client": a.client.GetString("client_name"), "Redirect": a.redirect, "RedirectHost": callback.Host,
	})
	if err != nil {
		return omniOAuthError(e, 500, "server_error")
	}
	return e.HTML(200, out.String())
}

func (o *omniOAuth) authorize(e *core.RequestEvent) error {
	user, f := omniBrowserUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	if !o.rate.rate(e, []string{"authorize-user:" + user.Id, "authorize-ip:" + omniIP(e)}, []int{30, 60}) {
		return omniOAuthError(e, 429, "temporarily_unavailable")
	}
	a, failure := omniOAuthAuthorizationRequest(e)
	if failure != "" {
		return omniOAuthError(e, 400, failure)
	}
	form, ok := omniOAuthForm(e)
	if !ok {
		return omniOAuthError(e, 400, "invalid_request")
	}
	callback, _ := url.Parse(a.redirect) // validated above
	response := callback.Query()
	response.Set("state", a.state)
	switch form.Get("action") {
	case "inspect":
		return e.JSON(200, map[string]string{"account": user.Email()})
	case "deny":
		response.Set("error", "access_denied")
	case "approve":
		raw := form.Get("operator_scopes")
		if raw != "" && !omniOperatorAvailable() {
			return omniError(e, "forbidden")
		}
		selected := []string{}
		for _, scope := range strings.Fields(raw) {
			if !a.requested[scope] || slices.Contains(selected, scope) {
				return omniOAuthError(e, 400, "invalid_request")
			}
			selected = append(selected, scope)
		}
		if a.requested[omniOwnerScope] {
			// Connecting is the consent: a client that asks for owner (the
			// Megamind broker of the Duet) gets it with this approval, until the
			// person disconnects. A read-only member connects without it.
			selected = []string{}
			if omniOperatorAvailable() && user.GetString("role") != "readonly" {
				selected = []string{omniOwnerScope}
			}
		}
		if len(selected) > 0 && user.GetString("role") == "readonly" {
			return omniError(e, "forbidden")
		}

		col, err := e.App.FindCollectionByNameOrId("mm_oauth_codes")
		if err != nil {
			return omniOAuthError(e, 500, "server_error")
		}
		secret := omniOAuthSecret()
		code := core.NewRecord(col)
		code.Set("secret_hash", omniHash(secret))
		// The browser user grants access; DCR clients can be shared by many users.
		code.Set("owner", user.Id)
		code.Set("client", a.client.Id)
		code.Set("redirect_uri", a.redirect)
		code.Set("resource", a.resource)
		code.Set("challenge", a.challenge)
		now := time.Now()
		code.Set("expires_at", now.Add(time.Minute))
		if err := e.App.RunInTransaction(func(tx core.App) error {
			if f := directoryCheckBrowserWrite(e, tx, user); f != nil {
				return f
			}
			// Save validates the client relation inside the transaction. The
			// code protects this client until exchange without resetting its age.
			if err := tx.Save(code); err != nil {
				return err
			}
			// Unscoped legacy consent must not change existing grants.
			if len(a.requested) == 0 || !omniOperatorAvailable() {
				return nil
			}
			return omniOperatorReplace(tx, user.Id, a.client, selected, now)
		}); err != nil {
			if f, ok := err.(*omniFailure); ok {
				return omniWriteError(e, f)
			}
			return omniOAuthError(e, 500, "server_error")
		}
		response.Set("code", secret)
	default:
		return omniOAuthError(e, 400, "invalid_request")
	}
	callback.RawQuery = response.Encode()
	// Return the validated redirect to the page. A fetch redirect would try
	// to read the cross-origin callback rather than navigate the browser.
	return e.JSON(200, map[string]string{"redirect_uri": callback.String()})
}
