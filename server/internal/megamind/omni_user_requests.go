package megamind

import (
	"encoding/base64"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
)

func omniOwnerOfAddress(app core.App, kind, value string) string {
	switch kind {
	case "actor":
		return value
	case "device":
		if r, err := app.FindRecordById("mm_devices", value); err == nil {
			return r.GetString("owner")
		}
	case "session":
		if r, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": value}); err == nil {
			return r.GetString("owner")
		}
	}
	return ""
}

func omniRequestRecipient(app core.App, r *core.Record) string {
	if owner := r.GetString("to_owner"); owner != "" {
		return owner
	}
	return omniOwnerOfAddress(app, r.GetString("to_kind"), r.GetString("to_value"))
}

type omniRequestHandler struct {
	actorSession   bool
	threadedAnswer bool
	session        string
	via            string
	user           *core.Record
	senderOwner    string
	senderVia      string
	// keepPending leaves acked_at unset so the inbox still offers the item.
	keepPending bool
}

func omniRequestConflict(r *core.Record, by omniRequestHandler, reason, message string) *omniFailure {
	status := r.GetString("status")
	detail := map[string]any{
		"reason":  reason,
		"status":  status,
		"allowed": append([]string{}, omniRequestTransitions[status]...),
	}
	if by.session != "" && r.GetString("handled_by_session") == by.session {
		detail["handled_by_session"] = by.session
	}
	if updated := r.GetDateTime("updated_at"); !updated.IsZero() {
		detail["updated_at"] = omniStamp(updated.Time())
	}
	return &omniFailure{Code: "conflict", Message: message, Detail: detail}
}

// omniRequestCancelledResult is the result a request cancelled by its sender
// carries. Keep the readable reason for clients displaying a generic final state.
const omniRequestCancelledResult = "Cancelled by the sender."

// omniRequestCancel ends an open request on behalf of the account that sent it.
func omniRequestCancel(tx core.App, r *core.Record, result string, by omniRequestHandler) *omniFailure {
	current := r.GetString("status")
	if current == "expired" || len(omniRequestTransitions[current]) == 0 {
		return omniRequestConflict(r, by, "closed", "Request is already "+current+".")
	}
	if f := omniV7Scan(result, nil); f != nil {
		return f
	}
	text := omniRequestCancelledResult
	if result != "" {
		text += " " + result
	}
	now := time.Now()
	r.Set("status", "cancelled")
	r.Set("result", text)
	r.Set("result_session_id", by.session)
	r.Set("result_owner_id", by.senderOwner)
	r.Set("result_via", by.senderVia)
	r.Set("reply_from_owner_id", by.senderOwner)
	r.Set("reply_from_via", by.senderVia)
	r.Set("updated_at", now)
	if err := tx.Save(r); err != nil {
		return omniFail("upstream_unavailable")
	}
	return nil
}

// The caller holds a transaction and has already checked destination ownership.
// Contract conflicts return nil from the transaction so the expiry is committed.
func omniRequestTransition(tx core.App, r *core.Record, status, result string, by omniRequestHandler) *omniFailure {
	save := tx.Save
	if by.threadedAnswer && r.GetString("from_session") == "" {
		// Imported requests can lack the now-required origin session. Do not
		// invent one to save the validated transition on that existing row.
		save = tx.SaveNoValidate
	}
	current := r.GetString("status")
	allowed := omniRequestTransitions[current]
	if current != "expired" && len(allowed) == 0 {
		return omniRequestConflict(r, by, "closed", "Request is already "+current+".")
	}
	if current == "expired" || (omniPendingPersonRequest(r) && omniPersonHoldElapsed(r, time.Now()) || !omniPendingPersonRequest(r) && omniExpired(r, "expires_at")) {
		if current != "expired" {
			r.Set("status", "expired")
			r.Set("updated_at", time.Now())
			if err := save(r); err != nil {
				return omniFail("upstream_unavailable")
			}
		}
		return omniRequestConflict(r, by, "expired", "Request expired at "+omniStamp(r.GetDateTime("expires_at").Time())+".")
	}
	if !slices.Contains(allowed, status) {
		return omniRequestConflict(r, by, "transition", "Cannot change request status from "+current+" to "+status+".")
	}
	// Answering in one call carries the answer: sent -> done or failed needs
	// a result.
	if current == "sent" && (status == "done" || status == "failed") && strings.TrimSpace(result) == "" {
		return omniRequestConflict(r, by, "transition", "Add result: answering a request in one call ("+status+") carries the answer.")
	}
	if f := omniV7Scan(result, nil); f != nil {
		return f
	}
	now := time.Now()
	r.Set("status", status)
	// A status-only update keeps the old result for compatibility, but
	// must not give that old text the new handler's authority.
	r.Set("reply_from_owner_id", by.senderOwner)
	if result != "" || r.GetString("result") == "" {
		r.Set("reply_from_via", by.senderVia)
	} else {
		r.Set("reply_from_via", "")
	}
	if result != "" {
		// Every explicit submission is an authorship, even of identical text;
		// only a status-only update keeps the earlier author.
		r.Set("result_session_id", by.session)
		r.Set("result", result)
		// Keep the result's author even if a later transition only changes status.
		r.Set("result_owner_id", by.senderOwner)
		r.Set("result_via", by.senderVia)
	}
	r.Set("handled_by_session", by.session)
	r.Set("reply_via", by.via)
	r.Set("handled_by", "")
	r.Set("handled_by_name", "")
	if by.user != nil {
		r.Set("handled_by", by.user.Id)
		r.Set("handled_by_name", omniOwnerName(by.user))
	}
	r.Set("updated_at", now)
	if by.actorSession {
		omniRecordInboxHandling(r, by.session, now)
	}
	if r.GetDateTime("acked_at").IsZero() && !by.keepPending {
		r.Set("acked_at", now)
	}
	if err := save(r); err != nil {
		return omniFail("upstream_unavailable")
	}
	return nil
}

// omniUserRequestBase is the shared item of GET /me/requests and the reply route.
func omniUserRequestBase(app core.App, r *core.Record, viewer string) map[string]any {
	item := omniRequestItem(app, r, viewer)
	if via := r.GetString("reply_via"); via != "" {
		item["reply_via"] = via
	}
	return item
}

func omniUserRequestItem(app core.App, r *core.Record, viewer string) map[string]any {
	item := omniUserRequestBase(app, r, viewer)
	item["to_owner_name"] = ""
	item["to_label"] = ""
	if owner := r.GetString("to_owner"); owner != "" {
		if user, err := app.FindRecordById("users", owner); err == nil {
			item["to_owner_name"] = omniOwnerName(user)
		}
	}
	if r.GetString("to_kind") == "session" {
		if agent, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": r.GetString("to_value")}); err == nil {
			item["to_label"] = agent.GetString("label")
		}
	}
	return item
}

// Cursor includes the id to avoid losing requests with the same millisecond.
// A bare timestamp is also accepted for callers of the initial planned contract.
func omniUserRequestsList(e *core.RequestEvent) error {
	user, _, f := omniPrincipal(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	q := e.Request.URL.Query()
	params := dbx.Params{"u": user.Id}
	var filter string
	switch q.Get("box") {
	case "", "inbox":
		filter = "to_owner = {:u}"
	case "outbox":
		filter = "from_owner = {:u}"
	case "all":
		filter = "(to_owner = {:u} || from_owner = {:u})"
	default:
		return omniError(e, "invalid_request")
	}
	switch status := q.Get("status"); status {
	case "":
	case "open":
		filter += " && (status = 'sent' || status = 'accepted' || status = 'in_progress')"
	case "closed":
		filter += " && (status = 'declined' || status = 'done' || status = 'failed' || status = 'cancelled' || status = 'expired')"
	case "sent", "accepted", "in_progress", "declined", "done", "failed", "cancelled", "expired":
		filter += " && status = {:status}"
		params["status"] = status
	default:
		return omniError(e, "invalid_request")
	}
	limit := 50
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			return omniError(e, "invalid_request")
		}
		limit = n
	}
	if raw := q.Get("cursor"); raw != "" {
		if len(raw) > 256 {
			return omniError(e, "invalid_request")
		}
		stamp, id := raw, ""
		if decoded, err := base64.RawURLEncoding.DecodeString(raw); err == nil {
			parts := strings.Split(string(decoded), "|")
			if len(parts) != 2 || !omniRecordID.MatchString(parts[1]) {
				return omniError(e, "invalid_request")
			}
			stamp, id = parts[0], parts[1]
		}
		at, err := types.ParseDateTime(stamp)
		if err != nil || at.IsZero() {
			return omniError(e, "invalid_request")
		}
		params["cursor"] = at.String()
		if id == "" {
			filter += " && created < {:cursor}"
		} else {
			filter += " && (created < {:cursor} || (created = {:cursor} && id < {:cursor_id}))"
			params["cursor_id"] = id
		}
	}
	records, err := e.App.FindRecordsByFilter("mm_requests", "("+filter+") && board_state = ''", "-created,-id", limit+1, 0, params)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	var next any
	if len(records) > limit {
		records = records[:limit]
		last := records[len(records)-1]
		next = base64.RawURLEncoding.EncodeToString([]byte(last.GetDateTime("created").String() + "|" + last.Id))
	}
	owners, sessions := []any{}, []any{}
	for _, r := range records {
		if owner := r.GetString("to_owner"); owner != "" {
			owners = append(owners, owner)
		}
		if r.GetString("to_kind") == "session" {
			sessions = append(sessions, r.GetString("to_value"))
		}
	}
	ownerNames, sessionLabels := map[string]string{}, map[string]string{}
	if len(owners) > 0 {
		users, _ := e.App.FindAllRecords("users", dbx.In("id", owners...))
		for _, owner := range users {
			ownerNames[owner.Id] = omniOwnerName(owner)
		}
	}
	if len(sessions) > 0 {
		agents, _ := e.App.FindAllRecords("mm_agents", dbx.In("session_id", sessions...))
		for _, agent := range agents {
			sessionLabels[agent.GetString("session_id")] = agent.GetString("label")
		}
	}
	items := make([]map[string]any, 0, len(records))
	for _, r := range records {
		item := omniUserRequestBase(e.App, r, user.Id)
		item["to_owner_name"] = ownerNames[r.GetString("to_owner")]
		item["to_label"] = ""
		if r.GetString("to_kind") == "session" {
			item["to_label"] = sessionLabels[r.GetString("to_value")]
		}
		items = append(items, item)
	}
	return e.JSON(http.StatusOK, map[string]any{"items": items, "next_cursor": next})
}

// omniUserRequestTransition revalidates the authenticated identity in the same
// transaction as the write; records obtained before decoding may be stale.
func omniUserRequestTransition(tx core.App, r *core.Record, status, result string, user, device *core.Record) *omniFailure {
	current, f := omniCurrentUser(tx, user.Id)
	if f != nil {
		return f
	}
	if !slices.Contains([]string{"admin", "user"}, current.GetString("role")) {
		return omniFail("forbidden")
	}
	via := "session"
	if device != nil {
		via = "device"
		active, err := tx.FindRecordById("mm_devices", device.Id)
		if err != nil || omniDeviceStatus(active) != "active" || active.GetString("owner") != current.Id ||
			active.GetString("credential_hash") != device.GetString("credential_hash") {
			return omniFail("unauthenticated")
		}
	}
	if r.GetString("to_owner") != current.Id {
		return omniFail("forbidden")
	}
	// A person accepting in the app agrees to the work; one of their sessions
	// still has to receive it, so the item stays pending in the inbox.
	// Answering directly with status "done" and a non-empty result closes the
	// request in one step without waking an agent.
	keep := status == "accepted" && r.GetString("to_kind") == "actor" && r.GetDateTime("acked_at").IsZero()
	return omniRequestTransition(tx, r, status, result, omniRequestHandler{
		user:           current,
		via:            via,
		senderOwner:    current.Id,
		senderVia:      omniSenderVia(device),
		keepPending:    keep,
		threadedAnswer: status == "done" && result != "",
	})
}

func omniUserRequestReply(e *core.RequestEvent) error {
	user, device, f := omniPrincipal(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	if !slices.Contains([]string{"admin", "user"}, user.GetString("role")) {
		return omniError(e, "forbidden")
	}
	var input struct {
		Status string `json:"status"`
		Result string `json:"result"`
	}
	if err := omniDecode(e, &input); err != nil || !slices.Contains([]string{"accepted", "declined", "in_progress", "done", "failed"}, input.Status) || !omniArgResult(input.Result) {
		return omniError(e, "invalid_request")
	}
	var request *core.Record
	var failure *omniFailure
	err := e.App.RunInTransaction(func(tx core.App) error {
		var f *omniFailure
		if device == nil {
			f = directoryCheckBrowserWrite(e, tx, user)
		} else {
			f = directoryCheckDeviceWrite(tx, user, device)
		}
		if f != nil {
			return f
		}
		id := e.Request.PathValue("id")
		r, err := tx.FindRecordById("mm_requests", id)
		if err != nil || r.GetString("board_state") != "" {
			failure = omniLookupMiss("request", id)
			return nil
		}
		failure = omniUserRequestTransition(tx, r, input.Status, input.Result, user, device)
		if failure != nil && failure.Code == "upstream_unavailable" {
			return failure
		}
		request = r
		return nil
	})
	if err != nil {
		return omniDBError(e, err)
	}
	if failure != nil {
		return omniWriteError(e, failure)
	}
	// Replies on this route do not produce the tool-only handoff side effect.
	return e.JSON(http.StatusOK, omniUserRequestItem(e.App, request, user.Id))
}
