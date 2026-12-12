package megamind

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
	"github.com/pocketbase/pocketbase/tools/security"
)

// These paths already pass the cloud ingress allowlist. The private API uses
// the registered company prefix just like the other /me endpoints.
const omniOwnerConsentPagePath = "/static/owner-consent"
const omniOwnerConsentAPIPath = "/me/owner-consent"

//go:embed omni_owner_consent.html
var omniOwnerConsentHTML string

//go:embed omni_owner_consent.js
var omniOwnerConsentJS string

var omniOwnerConsentTemplate = template.Must(template.New("owner-consent").Parse(omniOwnerConsentHTML))

func registerOmniOwnerConsent(se *core.ServeEvent, g *router.RouterGroup[*core.RequestEvent]) {
	se.Router.GET(omniOwnerConsentPagePath, func(e *core.RequestEvent) error {
		if !directoryAccountLogin() {
			return e.NotFoundError("", nil)
		}
		h := e.Response.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		var body strings.Builder
		err := omniOwnerConsentTemplate.Execute(&body, map[string]string{
			"API": companyAPIPrefix() + omniOwnerConsentAPIPath, "Login": directoryLoginURL(), "Company": Tenant(),
		})
		if err != nil {
			return err
		}
		return e.HTML(http.StatusOK, body.String())
	}).Unbind(apis.DefaultActivityLoggerMiddlewareId)
	se.Router.GET(omniOwnerConsentPagePath+".js", func(e *core.RequestEvent) error {
		e.Response.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		return e.String(http.StatusOK, omniOwnerConsentJS)
	})
	// Use the company group so the regular directory guard and body limit apply.
	g.GET(omniOwnerConsentAPIPath, omniOwnerConsentGet)
	g.POST(omniOwnerConsentAPIPath, omniOwnerConsentPost)
}

func omniOwnerConsentUser(e *core.RequestEvent) (*core.Record, *omniFailure) {
	e.Response.Header().Set("Cache-Control", "no-store")
	if !directoryAccountLogin() {
		return nil, omniFail("not_found")
	}
	user, f := omniBrowserUser(e)
	if f != nil {
		return nil, f
	}
	if !omniOperatorAvailable() {
		return nil, omniFail("forbidden")
	}
	return user, omniOwnerConsentMembership(e.App, user.Id)
}

func omniOwnerConsentMembership(app core.App, actor string) *omniFailure {
	member, err := directoryFind(app, "user", actor)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && member.GetString("state") != "active") {
		return omniFail("not_a_member")
	}
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	return nil
}

type omniOwnerConnector struct {
	ID         string   `db:"client_id" json:"id"`
	Name       string   `db:"client_name" json:"name"`
	Registered string   `db:"registered_at" json:"registered"`
	LastUsed   string   `db:"last_used" json:"last_used"`
	Redirects  string   `db:"redirect_uris" json:"-"`
	Hosts      []string `db:"-" json:"hosts"`
}

// Only issued OAuth credentials for this actor and the current MCP resource
// count. An expired access token can still have a usable refresh token.
const omniOwnerConnectors = `FROM mm_oauth_clients c JOIN mm_devices d ON d.oauth_client = c.id
	WHERE c.client_id != {:desktop} AND d.owner = {:actor} AND d.source = 'oauth'
	AND d.oauth_audience = {:resource} AND d.revoked_at = ''
	AND (d.expires_at > {:now} OR (c.allow_refresh = 1 AND EXISTS (
		SELECT 1 FROM mm_oauth_refresh r WHERE r.client = c.id AND r.device = d.id
		AND r.resource = {:resource} AND r.used_at = '' AND r.expires_at > {:now}
	)))`

func omniOwnerConnectorParams(actor, resource string, now time.Time) dbx.Params {
	return dbx.Params{"desktop": "hub-" + Tenant(), "actor": actor, "resource": resource, "now": omniDate(now)}
}

// Bind the short-lived review to this exact browser bearer, account and hub.
// Domain separation keeps it distinct from a PocketBase authentication token.
func omniOwnerConsentKey(user *core.Record, bearer, resource string) string {
	return "mm-owner-consent\x00" + resource + "\x00" + omniHash(bearer) + "\x00" + user.GetString("tokenKey")
}

func omniOwnerConsentGet(e *core.RequestEvent) error {
	user, f := omniOwnerConsentUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	u, err := omniOAuthEndpoints()
	if err != nil {
		return omniDBError(e, err)
	}
	clients := []omniOwnerConnector{}
	err = e.App.DB().NewQuery(`SELECT c.client_id, c.client_name, c.registered_at, c.redirect_uris,
		MAX(d.last_used_at) AS last_used ` + omniOwnerConnectors + ` GROUP BY c.id
		ORDER BY last_used DESC, c.registered_at DESC, c.client_id`).
		Bind(omniOwnerConnectorParams(user.Id, u.resource, time.Now())).All(&clients)
	if err != nil {
		return omniDBError(e, err)
	}
	for i := range clients {
		var redirects []string
		if err := json.Unmarshal([]byte(clients[i].Redirects), &redirects); err != nil {
			return omniDBError(e, err)
		}
		for _, redirect := range redirects {
			if target, err := url.Parse(redirect); err == nil && target.Host != "" && !slices.Contains(clients[i].Hosts, target.Host) {
				clients[i].Hosts = append(clients[i].Hosts, target.Host)
			}
		}
	}
	grants, err := e.App.FindRecordsByFilter("mm_operator_grants", "actor = {:actor}", "-created", 0, 0, dbx.Params{"actor": user.Id})
	if err != nil {
		return omniDBError(e, err)
	}
	if grants == nil {
		grants = []*core.Record{}
	}
	csrf, err := security.NewJWT(nil, omniOwnerConsentKey(user, omniBearer(e), u.resource), 5*time.Minute)
	if err != nil {
		return omniDBError(e, err)
	}
	return e.JSON(http.StatusOK, map[string]any{"account": user.Email(), "clients": clients, "grants": grants, "csrf": csrf, "can_grant": user.GetString("role") != "readonly"})
}

func omniOwnerConsentPost(e *core.RequestEvent) error {
	user, f := omniOwnerConsentUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	u, err := omniOAuthEndpoints()
	if err != nil {
		return omniDBError(e, err)
	}
	origin, _ := url.Parse(u.issuer) // already validated by omniOAuthEndpoints
	if e.Request.Header.Get("Origin") != origin.Scheme+"://"+origin.Host {
		return omniError(e, "forbidden")
	}
	var body struct {
		Action string `json:"action"`
		ID     string `json:"id"`
	}
	if omniDecode(e, &body) != nil || body.ID == "" || len(body.ID) > 64 || (body.Action != "grant" && body.Action != "revoke") {
		return omniError(e, "invalid_request")
	}
	err = e.App.RunInTransaction(func(tx core.App) error {
		if f := omniOwnerConsentMembership(tx, user.Id); f != nil {
			return f
		}
		// Account login is required here, so this also revalidates the
		// browser bearer under the same writer as membership removal.
		if f := directoryCheckBrowserWrite(e, tx, user); f != nil {
			return f
		}
		fresh, f := omniCurrentUser(tx, user.Id)
		if f != nil {
			return f
		}
		if _, err := security.ParseJWT(e.Request.Header.Get("X-Owner-Consent-CSRF"), omniOwnerConsentKey(fresh, omniBearer(e), u.resource)); err != nil {
			return omniFail("forbidden")
		}
		now := time.Now()
		if body.Action == "revoke" {
			return omniOperatorRevokeGrant(tx, user.Id, body.ID, now)
		}
		if fresh.GetString("role") == "readonly" {
			return omniFail("forbidden")
		}
		params := omniOwnerConnectorParams(user.Id, u.resource, now)
		params["client"] = body.ID
		var eligible int
		if err := tx.DB().NewQuery(`SELECT EXISTS (SELECT 1 ` + omniOwnerConnectors + ` AND c.client_id = {:client})`).Bind(params).Row(&eligible); err != nil {
			return err
		}
		if eligible == 0 {
			return omniFail("not_found")
		}
		client, err := omniOAuthClient(tx, body.ID)
		if err != nil {
			return err
		}
		return omniOperatorReplace(tx, user.Id, client, []string{omniOwnerScope}, now)
	})
	if err != nil {
		return omniDBError(e, err)
	}
	return e.NoContent(http.StatusNoContent)
}
