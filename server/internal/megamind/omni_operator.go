package megamind

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/henrygd/beszel/internal/hub/utils"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Owner is an OAuth credential scope, not a company membership role.
const omniOwnerScope = "owner"

var omniOperatorScopes = []struct{ Name, Risk string }{
	{"open", "Abrir sessões e enviar um primeiro comando em seus aparelhos."},
	{"close", "Encerrar suas sessões, inclusive com trabalho em andamento."},
	{"speak", "Enviar mensagens como operador às suas sessões."},
	{"read", "Ler o histórico das suas sessões."},
	{"attach", "Enviar arquivos às suas sessões."},
}

func omniOperatorAvailable() bool {
	auto, _ := utils.GetEnv("AUTO_LOGIN")
	header, _ := utils.GetEnv("TRUSTED_AUTH_HEADER")
	return auto == "" && header == ""
}

func omniOperatorRequested(raw string, ownerConsent bool) map[string]bool {
	out := map[string]bool{}
	for _, word := range strings.Fields(raw) {
		if ownerConsent && word == omniOwnerScope {
			out[word] = true
		}
		for _, scope := range omniOperatorScopes {
			if word == scope.Name {
				out[word] = true
			}
		}
	}
	return out
}

func omniOperatorReplace(app core.App, actor string, client *core.Record, scopes []string, now time.Time) error {
	id := client.GetString("client_id")
	r, err := omniOperatorGrant(app, actor, id)
	if errors.Is(err, sql.ErrNoRows) {
		if len(scopes) == 0 {
			return nil
		}
		r, err = omniOperatorNew(app, "mm_operator_grants")
	}
	if err != nil {
		return err
	}
	if len(scopes) == 0 {
		if r.GetDateTime("revoked_at").IsZero() {
			r.Set("revoked_at", now)
			return app.Save(r)
		}
		return nil
	}
	r.Set("actor", actor)
	r.Set("oauth_client_id", id)
	r.Set("client_label", client.GetString("client_name"))
	r.Set("scopes", scopes)
	r.Set("created_via", "consent")
	r.Set("created", now)
	// Grants do not expire: connecting is the consent, and it lasts until the
	// person disconnects (revokes). Nothing to renew.
	r.Set("expires_at", "")
	r.Set("revoked_at", "")
	return app.Save(r)
}

// omniOperatorLive reports whether a grant is in force: not revoked and, for
// a legacy grant that still carries a date, not past it.
func omniOperatorLive(r *core.Record) bool {
	if !r.GetDateTime("revoked_at").IsZero() {
		return false
	}
	return r.GetDateTime("expires_at").IsZero() || !omniExpired(r, "expires_at")
}

// omniOwnerGrantLive reports whether actor holds a live owner grant for the
// OAuth client id.
func omniOwnerGrantLive(app core.App, actor, clientID string) bool {
	if clientID == "" {
		return false
	}
	grant, err := omniOperatorGrant(app, actor, clientID)
	return err == nil && omniOperatorLive(grant) && slices.Contains(omniStringList(grant, "scopes"), omniOwnerScope)
}

func omniOperatorNew(app core.App, name string) (*core.Record, error) {
	c, err := app.FindCollectionByNameOrId(name)
	if err != nil {
		return nil, err
	}
	return core.NewRecord(c), nil
}

func omniOperatorGrant(app core.App, actor, client string) (*core.Record, error) {
	return app.FindFirstRecordByFilter("mm_operator_grants", "actor = {:a} && oauth_client_id = {:c}", dbx.Params{"a": actor, "c": client})
}

func omniOperatorClient(s omniScope) string {
	id, _ := omniOperatorClientID(s)
	return id
}

// omniOperatorClientID is omniOperatorClient with read failures reported: ""
// with a nil error means the device has no OAuth client.
func omniOperatorClientID(s omniScope) (string, error) {
	if s.device == nil || s.device.GetString("source") != "oauth" {
		return "", nil
	}
	r, err := s.app.FindRecordById("mm_oauth_clients", s.device.GetString("oauth_client"))
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return r.GetString("client_id"), nil
}

func omniOperatorGranted(s omniScope, scope string) bool {
	granted, _ := omniOperatorGrantedChecked(s, scope)
	return granted
}

// omniOperatorGrantedChecked is omniOperatorGranted with read failures
// reported instead of read as "no grant".
func omniOperatorGrantedChecked(s omniScope, scope string) (bool, error) {
	id, err := omniOperatorClientID(s)
	if err != nil {
		return false, err
	}
	return omniOperatorGrantedFor(s, id, scope)
}

// omniOperatorGrantedFor is omniOperatorGrantedChecked for the OAuth client
// id the caller already read ("" for none).
func omniOperatorGrantedFor(s omniScope, id, scope string) (bool, error) {
	if id == "" || s.user.GetString("role") == "readonly" {
		return false, nil
	}
	r, err := omniOperatorGrant(s.app, s.user.Id, id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !omniOperatorLive(r) {
		return false, nil
	}
	scopes := omniStringList(r, "scopes")
	// The owner grant carries the owner's own permissions: every operator scope.
	return len(scopes) > 0 && (scope == "" || slices.Contains(scopes, scope) || slices.Contains(scopes, omniOwnerScope)), nil
}

func omniOperatorPrincipal(e *core.RequestEvent) (*core.Record, *core.Record, *omniFailure) {
	urls, _ := omniOAuthEndpoints()
	if user, device, f := omniDeviceUserForAudience(e, urls.resource); f == nil || f.Code != "unauthenticated" {
		return user, device, f
	}
	user, f := omniBrowserUser(e)
	return user, nil, f
}

func omniOperatorList(collection string) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		user, _, f := omniOperatorPrincipal(e)
		if f != nil {
			return omniWriteError(e, f)
		}
		order, limit := "-created", 0
		if collection == "mm_operator_audit" {
			order, limit = "-at", 100
			if raw := e.Request.URL.Query().Get("limit"); raw != "" {
				n, err := strconv.Atoi(raw)
				if err != nil || n < 1 || n > 100 {
					return omniError(e, "invalid_request")
				}
				limit = n
			}
		}
		rs, err := e.App.FindRecordsByFilter(collection, "actor = {:a}", order, limit, 0, dbx.Params{"a": user.Id})
		if err != nil {
			return omniError(e, "upstream_unavailable")
		}
		if rs == nil {
			rs = []*core.Record{}
		}
		return e.JSON(http.StatusOK, map[string]any{"items": rs})
	}
}

func omniOperatorRevoke(e *core.RequestEvent) error {
	user, device, f := omniOperatorPrincipal(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	if device != nil && device.GetString("source") == "oauth" {
		// Grant management belongs to the browser and enrolled devices; an
		// OAuth connector must not revoke grants, even its own account's.
		return omniError(e, "forbidden")
	}
	err := e.App.RunInTransaction(func(tx core.App) error {
		var f *omniFailure
		if device != nil {
			f = directoryCheckDeviceWrite(tx, user, device)
		} else {
			f = directoryCheckBrowserWrite(e, tx, user)
		}
		if f != nil {
			return f
		}
		return omniOperatorRevokeGrant(tx, user.Id, e.Request.PathValue("id"), time.Now())
	})
	if err != nil {
		return omniDBError(e, err)
	}
	return e.NoContent(http.StatusNoContent)
}

func omniOperatorRevokeGrant(app core.App, actor, id string, now time.Time) error {
	r, err := app.FindRecordById("mm_operator_grants", id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && r.GetString("actor") != actor) {
		return omniFail("not_found")
	}
	if err != nil {
		return err
	}
	if !r.GetDateTime("revoked_at").IsZero() {
		return nil
	}
	r.Set("revoked_at", now)
	if err := app.Save(r); err != nil {
		return err
	}
	if !slices.Contains(omniStringList(r, "scopes"), omniOwnerScope) {
		return nil
	}
	// The owner grant is the connection (the Duet): revoking it disconnects
	// that client from this account, so its tokens stop working too.
	return omniOperatorDisconnect(app, actor, r.GetString("oauth_client_id"), now)
}

// omniOperatorDisconnect revokes the account's OAuth credentials of one
// client: its access tokens fail at once and its refresh tokens are refused.
func omniOperatorDisconnect(app core.App, actor, clientID string, now time.Time) error {
	devices, err := app.FindRecordsByFilter("mm_devices", "owner = {:a} && source = 'oauth' && oauth_client.client_id = {:c} && revoked_at = ''", "", 0, 0, dbx.Params{"a": actor, "c": clientID})
	if err != nil {
		return err
	}
	for _, d := range devices {
		d.Set("revoked_at", now)
		if err := app.Save(d); err != nil {
			return err
		}
	}
	return nil
}

// A native session send without new attachment arguments keeps its original
// permissions. Only the new self-handle path and O4 require operator scopes.
func omniOperatorSendKind(s omniScope, args map[string]any) (self, attach bool) {
	attach = args["attachments"] != nil || args["attachment_ids"] != nil
	to := strings.TrimSpace(omniArgString(args, "to"))
	if s.device.GetString("source") == "oauth" && strings.HasPrefix(to, "@") {
		target, _ := omniChatUserByHandle(s.app, to)
		self = target != nil && target.Id == s.user.Id
	}
	return
}

func omniOperatorSend(s omniScope, args map[string]any, self, attach bool) (any, *omniFailure) {
	var out any
	err := s.app.RunInTransaction(func(tx core.App) error {
		scoped := s
		scoped.app = tx
		if attach && omniCan(scoped, "attach", nil) != nil {
			return omniFail("forbidden")
		}
		if self && !omniOperatorGranted(scoped, "speak") {
			return omniFail("invalid_request")
		}
		to := omniArgString(args, "to")
		var destination *core.Record
		if self {
			if args["ask"] != nil || args["to_session"] != nil {
				return omniFail("invalid_request")
			}
			selected := omniInboxSession(tx, s.user.Id, "", time.Now())
			if selected == nil {
				return omniFail("no_active_session")
			}
			destination = selected
			to = selected.GetString("session_id")
		} else {
			target, f := omniResolve(scoped, to)
			if f != nil || target.kind != "session" || target.agent.GetString("owner") != s.user.Id {
				return omniFail("forbidden")
			}
			destination = target.agent
			to = target.agent.GetString("session_id")
		}
		forwarded := make(map[string]any, len(args))
		for k, v := range args {
			forwarded[k] = v
		}
		forwarded["to"] = to
		var files []*omniChatAttachment
		if attach {
			var f *omniFailure
			files, f = omniLoadOperatorAttachments(scoped, args)
			if f != nil {
				return f
			}
			if forwarded["body"] == "" {
				names := []string{}
				for _, a := range files {
					names = append(names, a.name)
				}
				forwarded["body"] = "[" + strings.Join(names, ", ") + "]"
			}
		}
		if destination.GetString("agent_protocol") == "v7" && omniOperatorGranted(scoped, "speak") {
			scoped.v7 = &omniV7Metadata{operator: true, repo: destination.GetString("repo_key")}
			if f := omniV7Scan(forwarded, files); f != nil {
				return f
			}
		}
		var f *omniFailure
		out, f = omniToolSendFiles(scoped, forwarded, files)
		if f != nil {
			return f
		}
		return nil
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	return out, nil
}

func omniAuditCall(s omniScope, name string, args map[string]any, payload any, f *omniFailure) error {
	_, operator := omniOperatorTools[name]
	if name == "send" {
		self, attach := omniOperatorSendKind(s, args)
		operator = self || attach
	}
	if name == "command_result" {
		operator = true
	}
	// v8: every state-changing control or coordination call is audited, for
	// device credentials as for OAuth clients.
	switch name {
	case "session_start", "session_steer", "session_stop", "delegate", "task":
		operator = !(name == "task" && omniArgString(args, "op") == "board")
	case "session_read":
		operator = omniArgString(args, "view") == "transcript"
	case "handoff":
		operator = args["to"] != nil || args["close_me"] != nil
	}
	if !operator {
		return nil
	}
	out, _ := payload.(map[string]any)
	if name == "attachment_upload" && f == nil && out["complete"] != true {
		return nil
	}
	r, err := omniOperatorNew(s.app, "mm_operator_audit")
	if err != nil {
		return err
	}
	r.Set("actor", s.user.Id)
	r.Set("oauth_client_id", omniOperatorClient(s))
	r.Set("action", name)
	r.Set("at", time.Now())
	r.Set("ok", f == nil)
	if f != nil {
		r.Set("error_code", f.Code)
	}
	cmd := omniArgString(args, "command_id")
	if cmd == "" {
		cmd = omniArgString(out, "command_id")
	}
	if omniArgRecordID(cmd) {
		r.Set("command_id", cmd)
	}
	session := omniArgString(args, "session_id")
	device := omniArgString(args, "device")
	switch name {
	case "send":
		if omniArgUUID(session) {
			r.Set("via_session", session)
		}
		r.Set("size", len(omniArgString(args, "body")))
		session = omniArgString(args, "to")
		if f == nil {
			for _, table := range []string{"mm_messages", "mm_requests"} {
				item, err := s.app.FindRecordById(table, omniArgString(out, "id"))
				if err != nil {
					continue
				}
				session = item.GetString("to_value")
				size := len(omniArgString(args, "body"))
				for _, file := range omniChatStoredAttachments(item) {
					size += int(file.Size)
				}
				r.Set("size", size)
				break
			}
		}
	case "attachment_upload":
		if f == nil {
			r.Set("size", omniArgInt(args, "size", 0))
		}
	case "command_result":
		if omniArgUUID(session) {
			r.Set("via_session", session)
		}
		if t := args["transcript"]; t != nil {
			blob, _ := json.Marshal(t)
			r.Set("size", len(blob))
		}
	}
	if cmd != "" && f == nil {
		if c, err := s.app.FindRecordById(omniCommands, cmd); err == nil && c.GetString("actor") == s.user.Id {
			session = c.GetString("session_id")
			device = c.GetString("device")
			if t := omniCommandJSON(c, "result")["transcript"]; name == "operator_command_status" && t != nil {
				blob, _ := json.Marshal(t)
				r.Set("size", len(blob))
			}
		}
	}
	if omniArgUUID(session) {
		r.Set("target_session", session)
	}
	if omniArgRecordID(device) {
		r.Set("target_device", device)
	}
	if r.GetString("via_session") == "" && s.device.GetString("source") == "oauth" {
		// These tools do not accept a caller session. If the connector registered
		// one, use its most recent session rather than the target as provenance.
		if a, err := s.app.FindRecordsByFilter("mm_agents", "owner={:a} && device={:d}", "-last_seen", 1, 0, dbx.Params{"a": s.user.Id, "d": s.device.Id}); err == nil && len(a) == 1 {
			r.Set("via_session", a[0].GetString("session_id"))
		}
	}
	return s.app.Save(r)
}

// omniOwnerVoice reports whether an item sent from agent (a session of the
// reader) is the owner's own voice: typed in the desktop app, or sent through
// an OAuth client (Claude Duet via the broker) holding a live owner grant.
func omniOwnerVoice(app core.App, agent *core.Record) bool {
	if !omniChatIsDesktop(agent) {
		return false
	}
	device, err := app.FindRecordById("mm_devices", agent.GetString("device"))
	if err != nil {
		return false
	}
	if device.GetString("source") != "oauth" {
		return true
	}
	client, err := app.FindRecordById("mm_oauth_clients", device.GetString("oauth_client"))
	if err != nil {
		return false
	}
	return omniOwnerGrantLive(app, agent.GetString("owner"), client.GetString("client_id"))
}
