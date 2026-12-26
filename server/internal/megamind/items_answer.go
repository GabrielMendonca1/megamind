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

// Answering an ask: the one state machine (items.go) applied to asks, and the
// answer item that carries a new state back to the asking session. An answer
// is an item like any other (kind message, reply_to the ask, data.update the
// state), so it lands by the one routing function: an ended asker's answer
// reaches its heir like every other item.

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

type omniRequestHandler struct {
	actorSession   bool
	threadedAnswer bool
	session        string
	via            string
	user           *core.Record
	senderOwner    string
	senderVia      string
	// keepPending leaves the item unread so the inbox still offers it.
	keepPending bool
	// quiet writes no answer item: the asker knows already.
	quiet bool
}

// omniRequestTransitions is the wire view of the state machine for asks.
func omniRequestAllowed(state string) []string {
	out := []string{}
	for _, next := range itemTransitions[state] {
		if next != stateCancelled && next != stateExpired {
			out = append(out, itemWireState(itemAsk, next))
		}
	}
	return out
}

func omniRequestConflict(r *core.Record, by omniRequestHandler, reason, message string) *omniFailure {
	state := r.GetString("state")
	detail := map[string]any{
		"reason":  reason,
		"status":  itemWireState(itemAsk, state),
		"allowed": omniRequestAllowed(state),
	}
	if by.session != "" && r.GetString("assignee") == by.session {
		detail["handled_by_session"] = by.session
	}
	if updated := r.GetDateTime("updated"); !updated.IsZero() {
		detail["updated_at"] = omniStamp(updated.Time())
	}
	return &omniFailure{Code: "conflict", Message: message, Detail: detail}
}

// omniRequestCancelledResult is the result a request cancelled by its sender carries.
const omniRequestCancelledResult = "Cancelled by the sender."

// omniRequestCancel ends an open request on behalf of the account that sent it.
func omniRequestCancel(tx core.App, r *core.Record, result string, by omniRequestHandler) *omniFailure {
	current := r.GetString("state")
	if ok, _ := itemMayTransition(itemAsk, current, stateCancelled, roleSender, result); !ok {
		return omniRequestConflict(r, by, "closed", "Request is already "+itemWireState(itemAsk, current)+".")
	}
	if f := omniSecretScan(result, nil); f != nil {
		return f
	}
	text := omniRequestCancelledResult
	if result != "" {
		text += " " + result
	}
	r.Set("state", stateCancelled)
	r.Set("result", text)
	itemSetData(r, "result_session_id", by.session, "result_owner_id", by.senderOwner, "result_via", by.senderVia, "ended_by", nil,
		"reply_from_owner_id", by.senderOwner, "reply_from_via", by.senderVia)
	return itemAnsweredWith(tx, r, by, nil)
}

// itemAnsweredWith saves a transition of an ask and writes its answer item and event.
func itemAnsweredWith(tx core.App, r *core.Record, by omniRequestHandler, save func(m core.Model) error) *omniFailure {
	now := time.Now()
	before := r.Original().GetString("state")
	r.Set("updated", now)
	if save == nil {
		save = tx.Save
	}
	if err := save(r); err != nil {
		return omniFail("upstream_unavailable")
	}
	if !by.keepPending {
		// Answered: it leaves the recipient's inbox.
		if err := receiptsReadAll(tx, r.Id, by.session, now); err != nil {
			return omniFail("upstream_unavailable")
		}
	}
	if err := itemAnswer(tx, r, by, now); err != nil {
		return omniFail("upstream_unavailable")
	}
	recipient := r.GetString("to_person")
	data := map[string]any{
		"request_id": r.Id, "title": omniTruncateRunes(r.GetString("title"), omniEventTitle), "status": itemWireState(itemAsk, r.GetString("state")),
		"previous_status": itemWireState(itemAsk, before), "from_id": r.GetString("from_person"), "from_name": itemDataString(r, "from_name"),
		"to_id": recipient, "to_name": omniEventUserName(tx, recipient),
	}
	if ended := itemDataString(r, "ended_by"); ended != "" {
		data["ended_by"] = ended
	}
	audience := []string{"p:" + r.GetString("from_person"), "p:" + recipient}
	for _, d := range omniRequestDevices(tx, omniTargetDevices(tx, "session", r.GetString("from_session")), recipient, r.GetString("from_person")) {
		audience = append(audience, "d:"+d)
	}
	eventAppend(tx, itemEvent{Kind: "request.updated", Item: r.Id, Audience: audience, Hint: "request_update", Data: data})
	if r.GetString("state") == stateAccepted && kindIsPerson(r) && by.keepPending {
		// Accepted in the app: wake the session that will receive it.
		if a, _ := itemPersonSession(tx, r, recipient, now); a != nil {
			eventAppend(tx, itemEvent{Item: r.Id, Audience: []string{"d:" + a.GetString("device")}, Hint: "request"})
		}
	}
	if omniSpawnWanted(tx, r) {
		if _, err := omniEnsureInboxSession(tx, r, now); err != nil {
			tx.Logger().Warn("megamind spawn failed", "item", r.Id, "error", err)
		}
	}
	return nil
}

func kindIsPerson(r *core.Record) bool {
	kind, _ := itemAddress(r)
	return kind == "actor"
}

// itemAnswer writes the answer item of an ask's new state for its asking
// session; an unread older answer of the same ask is superseded.
func itemAnswer(tx core.App, ask *core.Record, by omniRequestHandler, now time.Time) error {
	asker := ask.GetString("from_session")
	if by.quiet || asker == "" || itemDataBool(ask, "browser_origin") || !boardAnswers(tx, ask, by) {
		return nil // asked from the App: it reads /me/requests
	}
	if _, err := tx.DB().NewQuery(`UPDATE receipts SET read_at = {:now} WHERE read_at = '' AND item IN
 (SELECT id FROM items WHERE kind = 'message' AND reply_to = {:ask} AND json_extract(data, '$.update') IS NOT NULL)`).
		Bind(dbx.Params{"now": omniDate(now), "ask": ask.Id}).Execute(); err != nil {
		return err
	}
	answer, err := itemNew(tx, itemMessage)
	if err != nil {
		return err
	}
	if ask.GetString("state") != stateExpired {
		answer.Set("from_person", by.senderOwner)
		answer.Set("from_session", by.session)
		if by.senderVia == "oauth" || by.senderVia == "device" {
			answer.Set("via", by.senderVia)
		}
	}
	destination := asker
	if heir, dead, err := omniAnswerDestination(tx, asker, now); err == nil && !dead {
		destination = heir
	}
	answer.Set("to_session", destination)
	answer.Set("to_person", ask.GetString("from_person"))
	answer.Set("reply_to", ask.Id)
	answer.Set("thread", ask.Id)
	answer.Set("project", ask.GetString("project"))
	answer.Set("body", ask.GetString("result"))
	answer.Set("expires_at", now.Add(omniUpdateRehomeWindow))
	itemSetData(answer, "update", ask.GetString("state"))
	for _, k := range []string{"ended_by", "interrupted", "excerpt", "reason"} {
		itemSetData(answer, k, itemData(ask)[k])
	}
	if err := tx.Save(answer); err != nil {
		return err
	}
	return receiptEnsure(tx, answer.Id, ask.GetString("from_person"), destination)
}

// omniAnswerDestination is where an answer for an asking session goes: that
// session, or once it ended its heir. An asker that pulls (an mcp presence,
// an OAuth client) keeps its answers.
func omniAnswerDestination(app core.App, session string, now time.Time) (string, bool, error) {
	a, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session})
	if err != nil {
		return session, false, nil
	}
	if a.GetString("harness") == omniImplicitHarness && !omniPersonalSessionRow(a) || omniChatIsDesktop(a) {
		return session, false, nil
	}
	return omniSessionDestination(app, session, now)
}

// The caller holds a transaction and has already checked destination ownership.
// Contract conflicts return nil from the transaction so the expiry is committed.
func omniRequestTransition(tx core.App, r *core.Record, status, result string, by omniRequestHandler) *omniFailure {
	save := tx.Save
	if by.threadedAnswer && r.GetString("from_session") == "" {
		// Imported requests can lack the origin session: save without validation.
		save = tx.SaveNoValidate
	}
	current := r.GetString("state")
	next := itemStateFromWire(itemAsk, status)
	if current != stateExpired && itemTerminal(current) {
		return omniRequestConflict(r, by, "closed", "Request is already "+itemWireState(itemAsk, current)+".")
	}
	if current == stateExpired || (omniPendingPersonRequest(r) && omniPersonHoldElapsed(r, time.Now()) || !omniPendingPersonRequest(r) && omniExpired(r, "expires_at")) {
		if current != stateExpired {
			r.Set("state", stateExpired)
			if f := itemAnsweredWith(tx, r, omniRequestHandler{keepPending: true}, save); f != nil {
				return f
			}
		}
		return omniFailCommit(omniRequestConflict(r, by, "expired", "Request expired at "+omniStamp(r.GetDateTime("expires_at").Time())+"."))
	}
	ok, reason := itemMayTransition(itemAsk, current, next, roleRecipient, result)
	if !ok && reason == "result_required" {
		return omniRequestConflict(r, by, "transition", "Add result: answering a request in one call ("+status+") carries the answer.")
	}
	if !ok || next == stateCancelled || next == stateExpired {
		return omniRequestConflict(r, by, "transition", "Cannot change request status from "+itemWireState(itemAsk, current)+" to "+status+".")
	}
	if f := omniSecretScan(result, nil); f != nil {
		return f
	}
	r.Set("state", next)
	// A status-only update keeps the old result, but must not give that old
	// text the new handler's authority.
	replyVia := ""
	if result != "" || r.GetString("result") == "" {
		replyVia = by.senderVia
	}
	itemSetData(r, "reply_from_owner_id", by.senderOwner, "reply_from_via", replyVia)
	if result != "" {
		// Every explicit submission is an authorship, even of identical text.
		r.Set("result", result)
		itemSetData(r, "result_session_id", by.session, "result_owner_id", by.senderOwner, "result_via", by.senderVia)
	}
	r.Set("assignee", by.session)
	handledBy, handledName := "", ""
	if by.user != nil {
		handledBy, handledName = by.user.Id, omniOwnerName(by.user)
	}
	itemSetData(r, "reply_via", by.via, "handled_by", handledBy, "handled_by_name", handledName)
	if by.actorSession {
		itemSetData(r, "inbox_handled_by_session", by.session)
	}
	return itemAnsweredWith(tx, r, by, save)
}

func omniPendingPersonRequest(r *core.Record) bool {
	state := r.GetString("state")
	return r.GetString("kind") == itemAsk && kindIsPerson(r) && (state == stateOpen || state == stateAccepted)
}

const omniPersonMaxHold = 14 * 24 * time.Hour

func omniPersonHoldElapsed(r *core.Record, now time.Time) bool {
	return kindIsPerson(r) && !r.GetDateTime("created").Time().After(now.Add(-omniPersonMaxHold))
}

func omniToolRequestUpdate(s omniScope, args map[string]any) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "session_id"))
	if f != nil {
		return nil, f
	}
	status := omniArgString(args, "status")
	result := omniArgString(args, "result")
	end := sessionEndOf(args["session_end"])
	if r, err := itemFindKind(s.app, omniArgString(args, "id"), itemAsk); err == nil && r.GetString("place") == boardPlace {
		return boardToolUpdate(s, agent, r.Id, status, result)
	}
	var request *core.Record
	var failure *omniFailure
	// One transaction: two sessions of the same destination must not both
	// pass the transition check on the same state.
	err := s.app.RunInTransaction(func(tx core.App) error {
		id := omniArgString(args, "id")
		r, err := itemFindKind(tx, id, itemAsk)
		if err != nil {
			failure = omniLookupMiss(s.app, "request", id)
			return nil
		}
		addressed := omniItemAddressed(r, agent.GetString("session_id"), s.device.Id, s.user.Id, agent.GetString("project"))
		if kindIsPerson(r) {
			// An ask for a person belongs to that person, whatever the session's project.
			addressed = r.GetString("to_person") == s.user.Id && agent.GetString("owner") == s.user.Id
		}
		by := omniRequestHandler{session: agent.GetString("session_id"), senderOwner: s.user.Id, senderVia: omniSenderVia(s.device)}
		sender := r.GetString("from_person") == s.user.Id
		if isSessionTask(r) && (status != "cancelled" || r.GetString("to_session") == by.session) {
			if r.GetString("to_session") != by.session || status == "cancelled" || isTeamRun(r) { // its mm speaks for a team's session
				failure = &omniFailure{Code: "forbidden", Message: "Only the session that has the task reports on it, with done or failed. The one that gave it may cancel it."}
				return nil
			}
			failure = sessionTaskUpdate(tx, r, status, result, end, by)
			if failure != nil && failure.Code == "upstream_unavailable" {
				return failure
			}
			request = r
			return nil
		}
		if status == "cancelled" || !addressed && sender {
			// The sender may only cancel; the recipient answers.
			if !sender || status != "cancelled" {
				failure = &omniFailure{Code: "forbidden", Message: "Only the sender cancels a request (status cancelled); the recipient answers it (" + strings.Join(omniRequestAllowed(r.GetString("state")), ", ") + ")."}
				return nil
			}
			failure = omniRequestCancel(tx, r, result, by)
			if failure != nil && failure.Code == "upstream_unavailable" {
				return failure
			}
			if failure == nil {
				request = r
			}
			return nil
		}
		if !addressed {
			failure = omniFail("forbidden")
			return nil
		}
		by.actorSession = !omniChatIsDesktop(agent) && kindIsPerson(r)
		failure = omniRequestTransition(tx, r, status, result, by)
		if failure != nil {
			if failure.Code == "upstream_unavailable" {
				return failure
			}
			return nil
		}
		request = r
		return nil
	})
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if failure != nil {
		return nil, failure
	}
	item := omniRequestItem(s.app, request, s.user.Id)
	// Finishing a peer request records a handoff for the humans. The whole
	// company can read one: not what a session answers whoever opened it.
	if (status == "done" || status == "failed") && result != "" && !isSessionTask(request) {
		if handoff, f := omniCreateHandoff(s, agent, result, agent.GetString("branch"), omniStringList(agent, "paths")); f == nil {
			item["handoff_id"] = handoff.Id
		}
	}
	return item, nil
}

// omniUserRequestBase is the shared item of GET /me/requests and the reply route.
func omniUserRequestBase(app core.App, r *core.Record, viewer string) map[string]any {
	item := omniRequestItem(app, r, viewer)
	if via := itemDataString(r, "reply_via"); via != "" {
		item["reply_via"] = via
	}
	return item
}

func omniUserRequestItem(app core.App, r *core.Record, viewer string) map[string]any {
	item := omniUserRequestBase(app, r, viewer)
	item["to_owner_name"] = ""
	item["to_label"] = ""
	if owner := r.GetString("to_person"); owner != "" {
		if user, err := app.FindRecordById("users", owner); err == nil {
			item["to_owner_name"] = omniOwnerName(user)
		}
	}
	if session := r.GetString("to_session"); session != "" {
		if agent, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session}); err == nil {
			item["to_label"] = agent.GetString("label")
		}
	}
	return item
}

// GET /me/requests: the person's asks (inbox, outbox or all), newest first.
// The cursor includes the id so requests of the same millisecond are kept.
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
		// The task of a session is not the person's to answer.
		filter = "to_person = {:u} && client_id !~ 'open:%'"
	case "outbox":
		filter = "from_person = {:u}"
	case "all":
		filter = "(to_person = {:u} || from_person = {:u})"
	default:
		return omniError(e, "invalid_request")
	}
	switch status := q.Get("status"); status {
	case "":
	case "open":
		filter += " && (state = 'open' || state = 'accepted' || state = 'in_progress')"
	case "closed":
		filter += " && (state = 'declined' || state = 'done' || state = 'failed' || state = 'cancelled' || state = 'expired')"
	case "sent", "accepted", "in_progress", "declined", "done", "failed", "cancelled", "expired":
		filter += " && state = {:status}"
		params["status"] = itemStateFromWire(itemAsk, status)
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
	records, err := e.App.FindRecordsByFilter(omniItems, "("+filter+") && kind = 'ask' && place = ''", "-created,-id", limit+1, 0, params)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	var next any
	if len(records) > limit {
		records = records[:limit]
		last := records[len(records)-1]
		next = base64.RawURLEncoding.EncodeToString([]byte(last.GetDateTime("created").String() + "|" + last.Id))
	}
	items := make([]map[string]any, 0, len(records))
	for _, r := range records {
		items = append(items, omniUserRequestItem(e.App, r, user.Id))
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
	if r.GetString("place") == boardPlace {
		return boardPersonUpdate(tx, r, status, result, current, device)
	}
	if isSessionTask(r) {
		return omniFail("forbidden") // only its session and its mm answer it
	}
	if status == "cancelled" {
		if r.GetString("from_person") != current.Id {
			return omniFail("forbidden")
		}
		return omniRequestCancel(tx, r, result, omniRequestHandler{user: current, via: via, senderOwner: current.Id, senderVia: omniSenderVia(device)})
	}
	if r.GetString("to_person") != current.Id {
		return omniFail("forbidden")
	}
	// A person accepting in the app agrees to the work; one of their sessions
	// still has to receive it, so the item stays pending in the inbox.
	keep := status == "accepted" && kindIsPerson(r) && !itemRead(tx, r)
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
	if err := omniDecode(e, &input); err != nil || !slices.Contains([]string{"accepted", "declined", "in_progress", "done", "failed", "cancelled"}, input.Status) || !omniArgResult(input.Result) {
		return omniError(e, "invalid_request")
	}
	var request *core.Record
	var failure *omniFailure
	err := e.App.RunInTransaction(func(tx core.App) error {
		var f *omniFailure
		if device == nil {
			f = checkBrowserWrite(e, tx, user)
		} else {
			f = checkDeviceWrite(tx, user, device)
		}
		if f != nil {
			return f
		}
		id := e.Request.PathValue("id")
		r, err := itemFindKind(tx, id, itemAsk)
		if err != nil {
			failure = omniLookupMiss(e.App, "request", id)
			return nil
		}
		failure = omniUserRequestTransition(tx, r, input.Status, input.Result, user, device)
		if failure != nil && failure.Code == "upstream_unavailable" {
			return failure
		}
		request = r
		if r.GetString("place") == boardPlace && failure == nil {
			request, err = itemFind(tx, r.Id) // taken by an update of its own
		}
		return err
	})
	if err != nil {
		return omniDBError(e, err)
	}
	if failure != nil {
		return omniWriteError(e, failure)
	}
	// Replies on this route do not produce the tool-only handoff side effect.
	item := omniUserRequestItem(e.App, request, user.Id)
	if request.GetString("place") == boardPlace {
		view, err := boardThread(e.App, request, user.Id)
		if err != nil {
			return omniError(e, "upstream_unavailable")
		}
		item["post"] = view["post"]
	}
	return e.JSON(http.StatusOK, item)
}
