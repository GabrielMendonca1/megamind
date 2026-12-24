package megamind

import (
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// The write path of addressed items: a direct message to a session, a device
// or a person, an ask (a request or a delegated task), a handoff. Channel and
// DM posts are in items_chat.go. Every write stores the item, the receipt of
// its recipient and one event, in one transaction.

// itemFromSession stamps the author of an item from the authenticated
// principal (never from arguments).
func itemFromSession(r *core.Record, s omniScope, agent *core.Record) {
	r.Set("from_session", agent.GetString("session_id"))
	r.Set("from_device", s.device.Id)
	r.Set("from_person", s.user.Id)
	r.Set("via", omniSenderVia(s.device))
	itemSetData(r, "from_name", omniOwnerName(s.user), "from_label", agent.GetString("label"))
}

// itemCreated writes the receipt of the recipient and the event of a new
// addressed item (message or ask): the push hint for the devices that may
// take it, the feed row for the recipient.
func itemCreated(app core.App, r *core.Record, now time.Time) error {
	kind, value := itemAddress(r)
	recipient := r.GetString("to_person")
	session := ""
	if kind == "session" {
		session = value
	}
	if err := receiptEnsure(app, r.Id, recipient, session); err != nil {
		return err
	}
	hint := "message"
	if r.GetString("kind") == itemAsk {
		hint = "request"
	}
	audience := []string{"p:" + recipient}
	threaded := r.GetString("kind") == itemMessage && (r.GetString("reply_to") != "" || r.GetString("thread") != "")
	// A reply in a thread waits for an explicit read unless its session takes it now.
	if !threaded || kind == "session" && itemDelivery(app, r, now)["state"] != "held" {
		for _, d := range omniTargetDevices(app, kind, value) {
			audience = append(audience, "d:"+d)
		}
		if kind == "actor" {
			if a, _ := itemPersonSession(app, r, value, now); a != nil {
				audience = append(audience, "d:"+a.GetString("device"))
			}
		}
		if hint == "request" {
			for _, d := range omniRequestDevices(app, nil, recipient) {
				audience = append(audience, "d:"+d)
			}
		}
	} else {
		hint = ""
	}
	data := map[string]any{"kind": "direct", "id": r.Id, "from_id": r.GetString("from_person"), "from_name": itemDataString(r, "from_name"),
		"from_session": omniVisibleSession(app, r.GetString("from_session")), "from_label": omniTruncateRunes(itemDataString(r, "from_label"), omniEventTitle),
		"room": firstNonEmpty(itemDataString(r, "room_id"), r.GetString("project")), "from_self": r.GetString("from_person") == recipient}
	if r.GetString("kind") == itemAsk {
		data["kind"] = "request"
	}
	if title := r.GetString("title"); title != "" {
		data["title"] = omniTruncateRunes(title, omniEventTitle)
	}
	if thread := r.GetString("thread"); thread != "" {
		data["thread_id"] = thread
	}
	feed := "inbox.message"
	if recipient == "" {
		feed = "hint"
	}
	eventAppend(app, itemEvent{Kind: feed, Item: r.Id, Audience: audience, Hint: hint, Data: data})
	if r.GetString("kind") == itemAsk && omniSpawnWanted(app, r) {
		if _, err := omniEnsureInboxSession(app, r, now); err != nil {
			app.Logger().Warn("megamind spawn failed", "item", r.Id, "error", err)
		}
	}
	return nil
}

// omniReplay answers a repeated call with the item the first one created:
// every write carrying a request_id is idempotent by (session, request_id).
func omniReplay(s omniScope, session, requestID string, kinds []string, item func(*core.Record) map[string]any) (map[string]any, bool) {
	existing, err := itemByClient(s.app, s.user.Id, itemClient(session, requestID))
	if err != nil || !slices.Contains(kinds, existing.GetString("kind")) || existing.GetString("place") != "" {
		return nil, false
	}
	out := item(existing)
	out["replayed"] = true
	return out, true
}

func omniSendMessageFiles(s omniScope, args map[string]any, to string, attachments []*omniChatAttachment) (any, *omniFailure) {
	var out any
	err := s.app.RunInTransaction(func(tx core.App) error {
		s.app = tx
		var f *omniFailure
		out, f = omniSendMessageFilesTx(s, args, to, attachments)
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

func omniSendMessageFilesTx(s omniScope, args map[string]any, to string, attachments []*omniChatAttachment) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "from_session"))
	if f != nil {
		return nil, f
	}
	if agent.GetBool("hidden") && (s.stamp == nil || s.stamp.privateOrigin != agent.GetString("session_id")) {
		return nil, omniFail("forbidden")
	}
	session := agent.GetString("session_id")
	requestID := omniArgString(args, "request_id")
	now := time.Now()
	render := func(r *core.Record) map[string]any { return omniMessageItem(s.app, r, s.user.Id) }
	if replay, ok := omniReplay(s, session, requestID, []string{itemMessage}, render); ok {
		return replay, nil
	}
	var parent *core.Record
	if reply := omniArgString(args, "reply_to"); reply != "" {
		parent = omniLegacyReplyParent(s.app, reply)
		if parent == nil {
			return nil, omniFail("not_found")
		}
		if parent.GetString("kind") == itemMessage && !omniOwnPersonalThread(s, parent) {
			if kind, _ := itemAddress(parent); kind == "actor" || !omniItemAddressed(parent, session, s.device.Id, s.user.Id, agent.GetString("project")) {
				if f := omniRequireDirectReplyReceipt(s, agent, parent); f != nil {
					return nil, f
				}
			}
		}
	}
	var kind, value string
	waitsForHeir := false
	if parent != nil {
		if !omniReplyParticipant(s, parent) {
			return nil, omniFail("not_found")
		}
		kind, value, f = omniReplyDestination(parent, agent)
		if f != nil {
			return nil, f
		}
		if kind == "session" && s.steerMode == "" {
			// A reply to a session that has ended goes to its heir.
			heir, dead, err := omniSessionDestination(s.app, value, now)
			if err != nil {
				return nil, omniFail("upstream_unavailable")
			}
			value, waitsForHeir = heir, dead
		}
		if _, f := omniCurrentUser(s.app, parent.GetString("from_person")); f != nil {
			return nil, omniFail("not_found")
		}
	} else {
		var ok bool
		kind, value, ok = omniParseAddress(to)
		if !ok || (kind == "session" && value == session) {
			return nil, omniFail("invalid_request")
		}
		if f := omniDestination(s.app, kind, value, omniArgString(args, "to")); f != nil {
			return nil, f
		}
		if kind == "session" {
			if owner, f := omniClosedSessionOwner(s, value); f != nil {
				return nil, f
			} else if owner != "" && s.steerMode != "" {
				return nil, omniFailHint("conflict", "That session is closed. Start one with start_session.")
			}
			if s.steerMode == "" {
				// Exactly that session; once it has ended, its heir in the same
				// project. Never the person's other sessions.
				heir, dead, err := omniSessionDestination(s.app, value, now)
				if err != nil {
					return nil, omniFail("upstream_unavailable")
				}
				value, waitsForHeir = heir, dead
			}
		}
	}
	var queued int
	_ = s.app.DB().NewQuery("SELECT count(*) FROM items m WHERE m.kind = 'message' AND m.place = '' AND " + itemAddressSQL("m", kind, "v") + " AND " + itemUnreadSQL("m")).
		Bind(dbx.Params{"v": value}).Row(&queued)
	if queued >= omniQueueLimit {
		return nil, omniFail("rate_limited")
	}
	project := omniArgString(args, "project_id")
	if project == "" && s.device.GetString("source") != "oauth" {
		// An OAuth client's own session (a personal agent) has no project of its
		// work; without project_id its items have no project context.
		project = agent.GetString("project")
	}
	message, err := itemNew(s.app, itemMessage)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	itemFromSession(message, s, agent)
	itemSetAddress(message, kind, value, omniOwnerOfAddress(s.app, kind, value))
	if s.stamp != nil {
		project = s.stamp.room
		if s.stamp.privateOrigin != "" {
			itemSetData(message, "private_session", s.stamp.privateOrigin, "from_label", nil)
			message.Set("from_device", "")
		}
	}
	message.Set("project", project)
	message.Set("body", omniArgString(args, "body"))
	message.Set("client_id", itemClient(session, requestID))
	if parent != nil {
		message.Set("reply_to", parent.Id)
		message.Set("thread", omniReplyThread(parent))
	}
	message.Set("expires_at", now.Add(omniMessageTTL))
	if kind == "session" {
		if a, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": value}); err == nil && omniOAuthPresence(s.app, a) {
			// A personal agent reads what it awaits; the rest expires in a day.
			message.Set("expires_at", now.Add(omniOAuthSessionTTL))
		}
	}
	if s.steerMode != "" {
		itemSetData(message, "steer_mode", s.steerMode, "steer_sender_device", s.device.Id)
	}
	omniStoreStamp(message, s.stamp)
	omniStoreDirectAttachments(message, attachments)
	if kind == "actor" {
		if f := omniAdmitPersonItem(s.app, value, message); f != nil {
			return nil, f
		}
	}
	if err := s.app.Save(message); err != nil {
		// A concurrent replay of the same (session, request_id) loses the
		// unique index race; the contract still promises the replay.
		if replay, ok := omniReplay(s, session, requestID, []string{itemMessage}, render); ok {
			return replay, nil
		}
		return nil, omniFail("upstream_unavailable")
	}
	if err := itemCreated(s.app, message, now); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if kind == "session" {
		if err := sessionTasksResume(s.app, s.user.Id, value); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
	}
	if waitsForHeir {
		// No live session of the owner in that project: ask their desktop to
		// open one there; on hello the item moves to it (omniRehome).
		if dead, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": value}); err == nil && !dead.GetBool("hidden") {
			if _, _, err := directoryQueueInboxOpenFor(s.app, dead.GetString("owner"), dead.GetString("project"), "Megamind", message.Id, now); err != nil {
				return nil, omniFail("upstream_unavailable")
			}
		}
	}
	if parent != nil && parent.GetString("kind") == itemAsk && !isSessionTask(parent) && parent.GetString("to_person") == s.user.Id &&
		omniReplyMayAnswer(parent, agent, s.device.Id, s.user.Id) && !itemTerminal(parent.GetString("state")) {
		failure := omniRequestTransition(s.app, parent, "done", message.GetString("body"), omniRequestHandler{
			session: session, via: "session", senderOwner: s.user.Id, senderVia: omniSenderVia(s.device),
			actorSession: !omniChatIsDesktop(agent), threadedAnswer: true,
		})
		// An expired request can still have a conversation, but not a new result.
		if failure != nil && failure.Code != "conflict" {
			return nil, failure
		}
	}
	item := omniMessageItem(s.app, message, s.user.Id)
	item["replayed"] = false
	return item, nil
}

// omniReplyThread is the thread a reply to parent joins: parent's thread, or
// parent itself.
func omniReplyThread(parent *core.Record) string {
	if thread := parent.GetString("thread"); thread != "" {
		return thread
	}
	return parent.Id
}

func omniReplyParticipant(s omniScope, parent *core.Record) bool {
	if parent.GetString("place") != "" {
		_, f := omniChatReplyTarget(s, parent)
		return f == nil
	}
	from, recipient := parent.GetString("from_person"), parent.GetString("to_person")
	return from != "" && recipient != "" && (s.user.Id == from || s.user.Id == recipient)
}

// Only a missing origin uses the actor mailbox. Presence is not routing
// authority for a reply, and an explicit self-reply cannot fall back to election.
func omniReplyDestination(parent, agent *core.Record) (kind, value string, f *omniFailure) {
	if child := parent.GetString("to_session"); isSessionTask(parent) && child != "" && child != agent.GetString("session_id") {
		return "session", child, nil // an answer to the session at work
	}
	if origin := parent.GetString("from_session"); origin != "" {
		if origin == agent.GetString("session_id") {
			return "", "", omniChatSelfSessionFailure()
		}
		return "session", origin, nil
	}
	return "actor", parent.GetString("from_person"), nil
}

// omniLegacyReplyParent is the addressed item a reply_to names.
func omniLegacyReplyParent(app core.App, id string) *core.Record {
	r, err := itemFindKind(app, id, itemAsk, itemMessage)
	if err != nil || r.GetString("place") != "" || itemDataString(r, "update") != "" {
		return nil
	}
	return r
}

// omniItemAddressed reports whether an addressed item reaches the session
// (a person's item only within the session's project).
func omniItemAddressed(r *core.Record, session, device, owner, project string) bool {
	kind, value := itemAddress(r)
	return omniAddressed(kind, value, session, device, owner) &&
		(kind == "session" || r.GetString("project") == "" || r.GetString("project") == project)
}

// omniRequireDirectReplyReceipt: a direct reference names a delivery to one
// session; replying to it needs the receipt that read offered it there.
func omniRequireDirectReplyReceipt(s omniScope, agent, message *core.Record) *omniFailure {
	rc, ok := receiptOf(s.app, message.Id, s.user.Id)
	if !ok || rc.Session != agent.GetString("session_id") || rc.Read == "" && rc.LeaseUntil <= omniDate(time.Now()) {
		return omniFail("not_found")
	}
	return nil
}

func omniMessageItem(app core.App, r *core.Record, viewer string) map[string]any {
	kind, value := itemAddress(r)
	if kind == "session" && omniVisibleRequestSession(app, value, viewer) == "" {
		kind, value = "actor", r.GetString("to_person")
	}
	return map[string]any{
		"message_id": r.Id, "to": omniAddress(kind, value), "to_kind": kind,
		"request_id": itemRequestID(r), "status": "queued", "delivery": itemDelivery(app, r, time.Now()),
		"created_at": omniStamp(r.GetDateTime("created").Time()),
		"expires_at": omniStamp(r.GetDateTime("expires_at").Time()),
	}
}

func omniRequestCreate(s omniScope, args map[string]any, to string) (any, *omniFailure) {
	return omniRequestCreateFiles(s, args, to, nil)
}

func omniRequestCreateFiles(s omniScope, args map[string]any, to string, attachments []*omniChatAttachment) (any, *omniFailure) {
	var out any
	err := s.app.RunInTransaction(func(tx core.App) error {
		s.app = tx
		var f *omniFailure
		out, f = omniRequestCreateFilesTx(s, args, to, attachments)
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

func omniRequestCreateFilesTx(s omniScope, args map[string]any, to string, attachments []*omniChatAttachment) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "from_session"))
	if f != nil {
		return nil, f
	}
	session := agent.GetString("session_id")
	requestID := omniArgString(args, "request_id")
	render := func(r *core.Record) map[string]any {
		item := omniRequestItem(s.app, r, s.user.Id)
		item["delivery"] = itemDelivery(s.app, r, time.Now())
		return item
	}
	if strings.HasPrefix(to, "@") {
		// A handle can change between retries: replay before resolving it.
		if replay, ok := omniReplay(s, session, requestID, []string{itemAsk}, render); ok {
			return replay, nil
		}
		target, f := omniResolve(s, to)
		if f != nil {
			return nil, f
		}
		to = omniChatAddress(s.app, target)
	}
	if agent.GetBool("hidden") {
		return nil, omniFail("forbidden")
	}
	kind, value, ok := omniParseAddress(to)
	if !ok {
		return nil, omniFail("invalid_request")
	}
	// Reject self-addresses. Another session on this device is a valid
	// destination by UUID, even across projects.
	if (kind == "session" && value == session) || (kind == "device" && value == s.device.Id) {
		return nil, omniFail("invalid_request")
	}
	if replay, ok := omniReplay(s, session, requestID, []string{itemAsk}, render); ok {
		return replay, nil
	}
	if f := omniDestination(s.app, kind, value, omniArgString(args, "to")); f != nil {
		return nil, f
	}
	if kind == "session" {
		if owner, f := omniClosedSessionOwner(s, value); f != nil {
			return nil, f
		} else if owner != "" {
			kind, value = "actor", owner
		}
	}
	var open int
	_ = s.app.DB().NewQuery("SELECT count(*) FROM items m WHERE m.kind = 'ask' AND " + itemAddressSQL("m", kind, "v") + " AND m.state IN ('open','accepted','in_progress')").
		Bind(dbx.Params{"v": value}).Row(&open)
	if open >= omniOpenRequestLimit {
		return nil, omniFail("rate_limited")
	}
	now := time.Now()
	ttl := omniRequestTTL
	if hours := omniArgInt(args, "ttl_hours", 0); hours > 0 {
		ttl = time.Duration(hours) * time.Hour
	}
	project := omniArgString(args, "project_id")
	if project == "" && s.device.GetString("source") != "oauth" {
		project = agent.GetString("project")
	}
	request, err := itemNew(s.app, itemAsk)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	itemFromSession(request, s, agent)
	itemSetAddress(request, kind, value, omniOwnerOfAddress(s.app, kind, value))
	request.Set("project", project)
	request.Set("title", omniArgString(args, "title"))
	request.Set("body", omniArgString(args, "body"))
	request.Set("state", stateOpen)
	request.Set("client_id", itemClient(session, requestID))
	request.Set("expires_at", now.Add(ttl))
	request.Set("updated", now)
	if kind == "actor" {
		// The deadline a read renews (the person's item waits up to omniPersonMaxHold).
		itemSetData(request, "ttl", int64(ttl.Seconds()))
	}
	omniStoreStamp(request, s.stamp)
	omniStoreDirectAttachments(request, attachments)
	if kind == "actor" {
		if f := omniAdmitPersonItem(s.app, value, request); f != nil {
			return nil, f
		}
	}
	if err := s.app.Save(request); err != nil {
		if replay, ok := omniReplay(s, session, requestID, []string{itemAsk}, render); ok {
			return replay, nil
		}
		return nil, omniFail("upstream_unavailable")
	}
	if kind == "actor" {
		if f := omniCheckSelfDestination(s.app, request, now); f != nil {
			return nil, f
		}
	}
	if err := itemCreated(s.app, request, now); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	item := render(request)
	item["replayed"] = false
	return item, nil
}

// omniRequestItem is the wire of an ask (request) for a viewer.
func omniRequestItem(app core.App, r *core.Record, viewer string) map[string]any {
	result := r.GetString("result")
	kind, value := itemAddress(r)
	item := omniWithSender(map[string]any{
		"id": r.Id, "request_id": itemRequestID(r), "title": r.GetString("title"), "body": r.GetString("body"),
		"status": itemWireState(itemAsk, r.GetString("state")), "result": result, "project_id": r.GetString("project"),
		"from_session": omniVisibleRequestSession(app, r.GetString("from_session"), viewer), "from_device": r.GetString("from_device"),
		"from_owner": r.GetString("from_person"), "from_owner_name": itemDataString(r, "from_name"),
		"from_label": itemDataString(r, "from_label"),
		"to":         omniAddress(kind, value), "to_kind": kind,
		"handled_by_session": omniVisibleRequestSession(app, r.GetString("assignee"), viewer),
		"to_owner":           r.GetString("to_person"),
		"handled_by":         itemDataString(r, "handled_by"),
		"handled_by_name":    itemDataString(r, "handled_by_name"),
		"created_at":         omniStamp(r.GetDateTime("created").Time()),
		"updated_at":         omniStamp(r.GetDateTime("updated").Time()),
		"expires_at":         omniStamp(r.GetDateTime("expires_at").Time()),
	}, r.GetString("from_person"), r.GetString("via"))
	if r.GetString("place") == boardPlace {
		item["to"], item["to_kind"] = boardPlace, "board"
	}
	owner, via := itemDataString(r, "result_owner_id"), itemDataString(r, "result_via")
	if result != "" && omniKnownSender(owner, via) {
		item["result_owner_id"], item["result_via"] = owner, via
	}
	if spaceID := itemDataString(r, "space_id"); spaceID != "" {
		item["space_id"] = spaceID
	}
	if role := itemDataString(r, "from_role"); role != "" {
		item["from_role"] = role
	}
	return omniDirectAttachmentItems(item, r)
}

// omniRelatedRequest reports whether the principal is part of the referenced
// request (creator or addressee).
func omniRelatedRequest(s omniScope, agent *core.Record, id string) bool {
	request, err := itemFindKind(s.app, id, itemAsk)
	if err != nil {
		return false
	}
	session := agent.GetString("session_id")
	return request.GetString("from_session") == session ||
		omniItemAddressed(request, session, s.device.Id, s.user.Id, agent.GetString("project"))
}

// omniReplyMayAnswer: a threaded reply completes the request only when the
// replying session could have answered it through reply_request.
func omniReplyMayAnswer(r, agent *core.Record, device, user string) bool {
	if kind, value := itemAddress(r); kind == "actor" {
		return value == user && agent.GetString("owner") == user
	}
	return omniItemAddressed(r, agent.GetString("session_id"), device, user, agent.GetString("project"))
}

func omniToolHandoff(s omniScope, args map[string]any) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "session_id"))
	if f != nil {
		return nil, f
	}
	if agent.GetBool("hidden") {
		return nil, omniFail("forbidden")
	}
	branch := agent.GetString("branch")
	if _, ok := args["branch"]; ok {
		branch = strings.TrimSpace(omniArgString(args, "branch"))
	}
	paths := omniStringList(agent, "paths")
	if _, ok := args["paths"]; ok {
		paths = omniCleanPaths(omniArgStrings(args, "paths"))
	}
	record, f := omniCreateHandoff(s, agent, omniArgString(args, "summary"), branch, paths)
	if f != nil {
		return nil, f
	}
	return map[string]any{"id": record.Id, "session_id": agent.GetString("session_id"), "project_id": agent.GetString("project"),
		"branch": branch, "paths": paths, "created_at": omniStamp(record.GetDateTime("created").Time())}, nil
}

// omniCreateHandoff records what a session finished, for the humans.
func omniCreateHandoff(s omniScope, agent *core.Record, summary, branch string, paths []string) (*core.Record, *omniFailure) {
	var day int
	_ = s.app.DB().NewQuery("SELECT count(*) FROM items WHERE kind = 'handoff' AND from_session = {:s} AND created >= {:since}").
		Bind(dbx.Params{"s": agent.GetString("session_id"), "since": omniDate(time.Now().Add(-24 * time.Hour))}).Row(&day)
	if day >= omniHandoffsPerDay {
		return nil, omniFail("rate_limited")
	}
	record, err := itemNew(s.app, itemHandoff)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	itemFromSession(record, s, agent)
	record.Set("project", agent.GetString("project"))
	record.Set("body", summary)
	itemSetData(record, "branch", branch, "paths", paths)
	if err := s.app.Save(record); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	return record, nil
}

// omniAdmitPersonItem caps what waits for one person (count and bytes of the
// unread items addressed to them). Call in the write transaction.
func omniAdmitPersonItem(app core.App, owner string, item *core.Record) *omniFailure {
	if owner == "" || owner == "unassigned" {
		return nil
	}
	var totals struct {
		Count int   `db:"count"`
		Bytes int64 `db:"bytes"`
	}
	err := app.DB().NewQuery(`SELECT count(*) AS count, COALESCE(sum(length(CAST(m.body AS BLOB)) + COALESCE(length(CAST(m.parts AS BLOB)),0) + length(CAST(m.title AS BLOB))
  + COALESCE((SELECT sum(CAST(json_extract(value,'$.size') AS INTEGER)) FROM json_each(m.attachments_meta)),0)),0) AS bytes
 FROM receipts rc JOIN items m ON m.id = rc.item
 WHERE rc.person = {:owner} AND rc.read_at = '' AND m.from_person != '' AND m.to_session = '' AND m.to_device = '' AND m.created > {:cutoff}
  AND (m.place = '' OR m.place != {:channel}) AND (m.kind = 'message' OR (m.kind = 'ask' AND m.state IN ('open','accepted')))
  AND json_extract(m.data, '$.update') IS NULL`).Bind(dbx.Params{"owner": owner, "channel": Tenant(app), "cutoff": omniDate(time.Now().Add(-omniPersonMaxHold))}).One(&totals)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	size := int64(len(item.GetString("body")) + len(item.GetString("parts")) + len(item.GetString("title")))
	for _, meta := range omniChatStoredAttachments(item) {
		size += meta.Size
	}
	if totals.Count >= omniPersonItemCap || totals.Bytes+size > omniPersonByteCap {
		return &omniFailure{Code: "rate_limited", Message: "Recipient inbox is full; retry after items are handled or expire."}
	}
	return nil
}
