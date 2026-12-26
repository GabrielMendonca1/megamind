package megamind

import (
	"cmp"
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
		"room": cmp.Or(itemDataString(r, "room_id"), r.GetString("project")), "from_self": r.GetString("from_person") == recipient}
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

// itemReplay is what the first of a repeated call created: every write carrying
// a request_id is idempotent by (session, request_id).
func itemReplay(s omniScope, session, requestID, kind string) *core.Record {
	r, err := itemByClient(s.app, s.user.Id, itemClient(session, requestID))
	if err != nil || r.GetString("kind") != kind || r.GetString("place") != "" {
		return nil
	}
	return r
}

// sendInput is one thing a session says or asks. The caller has a transaction.
type sendInput struct {
	from      *core.Record // the sending session
	to        string       // as the caller wrote it
	toSession string       // the session of the person in to
	body      string
	title     string // of an ask
	ask       bool
	ttlHours  int
	project   string // omniHomeProject is none
	replyTo   string
	requestID string
	hold      bool // keep a message for a person who has no session open
	human     bool
	files     []*omniChatAttachment
	steer     string // how a steered session takes it
	private   bool   // from a personal session, whose address stays off the wire
	operator  bool   // the owner's own words, through a granted client
	repo      string
}

func (in sendInput) session() string { return in.from.GetString("session_id") }

// ownProject is the project an item gets from its session. The session of an
// OAuth client (a personal agent) has no project of its work.
func (in sendInput) ownProject(s omniScope) string {
	if s.device.GetString("source") == "oauth" {
		return ""
	}
	return in.from.GetString("project")
}

// messageCreate stores a message to a session, a device or a person; one with
// parent goes where its thread is.
func messageCreate(s omniScope, in sendInput, kind, value string, parent *core.Record) (*core.Record, *omniFailure) {
	agent, session := in.from, in.session()
	now := time.Now()
	if r := itemReplay(s, session, in.requestID, itemMessage); r != nil {
		return r, nil
	}
	if in.replyTo != "" && parent == nil {
		return nil, omniFail("not_found")
	}
	waitsForHeir := false
	var f *omniFailure
	if parent != nil {
		if parent.GetString("kind") == itemMessage && !omniOwnPersonalThread(s, parent) &&
			(kindIsPerson(parent) || !omniItemAddressed(parent, session, s.device.Id, s.user.Id, agent.GetString("project"))) {
			if f := omniRequireDirectReplyReceipt(s, agent, parent); f != nil {
				return nil, f
			}
		}
		if !omniReplyParticipant(s, parent) {
			return nil, omniFail("not_found")
		}
		if kind, value, f = omniReplyDestination(parent, agent); f != nil {
			return nil, f
		}
		if _, f := omniCurrentUser(s.app, parent.GetString("from_person")); f != nil {
			return nil, omniFail("not_found")
		}
	} else {
		if f := omniDestination(s.app, kind, value, in.to); f != nil {
			return nil, f
		}
		if kind == "session" {
			if owner, f := omniClosedSessionOwner(s, value); f != nil {
				return nil, f
			} else if owner != "" && in.steer != "" {
				return nil, omniFailHint("conflict", "That session is closed. Start one with start_session.")
			}
		}
	}
	if kind == "session" && in.steer == "" {
		// Exactly that session; once it has ended, its heir in the same
		// project. Never the person's other sessions.
		heir, dead, err := omniSessionDestination(s.app, value, now)
		if err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		value, waitsForHeir = heir, dead
	}
	var queued int
	_ = s.app.DB().NewQuery("SELECT count(*) FROM items m WHERE m.kind = 'message' AND m.place = '' AND " + itemAddressSQL("m", kind, "v") + " AND " + itemUnreadSQL("m")).
		Bind(dbx.Params{"v": value}).Row(&queued)
	if queued >= omniQueueLimit {
		return nil, omniFail("rate_limited")
	}
	message, err := itemNew(s.app, itemMessage)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	itemFromSession(message, s, agent)
	itemSetAddress(message, kind, value, omniOwnerOfAddress(s.app, kind, value))
	if in.private {
		itemSetData(message, "private_session", session, "from_label", nil)
		message.Set("from_device", "")
	} else if in.operator {
		itemSetData(message, "repo_key", in.repo, "operator_origin", true)
	} else {
		message.Set("project", in.ownProject(s))
	}
	message.Set("body", in.body)
	message.Set("client_id", itemClient(session, in.requestID))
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
	if in.steer != "" {
		itemSetData(message, "steer_mode", in.steer, "steer_sender_device", s.device.Id)
	}
	omniStoreDirectAttachments(message, in.files)
	if kind == "actor" {
		if f := omniAdmitPersonItem(s.app, value, message); f != nil {
			return nil, f
		}
	}
	if s.app.Save(message) != nil || itemCreated(s.app, message, now) != nil {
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
		failure := omniRequestTransition(s.app, parent, "done", in.body, omniRequestHandler{
			session: session, via: "session", senderOwner: s.user.Id, senderVia: omniSenderVia(s.device),
			actorSession: !omniChatIsDesktop(agent), threadedAnswer: true,
		})
		// An expired request can still have a conversation, but not a new result.
		if failure != nil && failure.Code != "conflict" {
			return nil, failure
		}
	}
	return message, nil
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

// askCreate stores an ask for a session, a device or a person; replayed is one
// this request_id made before.
func askCreate(s omniScope, in sendInput, kind, value string) (r *core.Record, replayed bool, f *omniFailure) {
	session := in.session()
	if in.from.GetBool("hidden") {
		return nil, false, omniFail("forbidden")
	}
	// Reject self-addresses. Another session on this device is a valid
	// destination by UUID, even across projects.
	if (kind == "session" && value == session) || (kind == "device" && value == s.device.Id) {
		return nil, false, omniFail("invalid_request")
	}
	if r := itemReplay(s, session, in.requestID, itemAsk); r != nil {
		return r, true, nil
	}
	if f := omniDestination(s.app, kind, value, in.to); f != nil {
		return nil, false, f
	}
	if kind == "session" {
		if owner, f := omniClosedSessionOwner(s, value); f != nil {
			return nil, false, f
		} else if owner != "" {
			kind, value = "actor", owner
		}
	}
	ttl := omniRequestTTL
	if in.ttlHours > 0 {
		ttl = time.Duration(in.ttlHours) * time.Hour
	}
	r, err := itemNew(s.app, itemAsk)
	if err != nil {
		return nil, false, omniFail("upstream_unavailable")
	}
	itemFromSession(r, s, in.from)
	itemSetAddress(r, kind, value, omniOwnerOfAddress(s.app, kind, value))
	r.Set("project", cmp.Or(in.project, in.ownProject(s)))
	r.Set("title", in.title)
	r.Set("body", in.body)
	r.Set("client_id", itemClient(session, in.requestID))
	if in.operator {
		itemSetData(r, "repo_key", in.repo, "operator_origin", true)
	}
	omniStoreDirectAttachments(r, in.files)
	return r, false, askSave(s.app, r, ttl)
}

// askSave stores a new ask, within the limits of whoever gets it.
func askSave(app core.App, r *core.Record, ttl time.Duration) *omniFailure {
	now := time.Now()
	kind, value := itemAddress(r)
	var open int
	_ = app.DB().NewQuery("SELECT count(*) FROM items m WHERE m.kind = 'ask' AND " + itemAddressSQL("m", kind, "v") + " AND m.state IN ('open','accepted','in_progress')").
		Bind(dbx.Params{"v": value}).Row(&open)
	if open >= omniOpenRequestLimit {
		return omniFail("rate_limited")
	}
	r.Set("state", stateOpen)
	r.Set("expires_at", now.Add(ttl))
	r.Set("updated", now)
	if kind == "actor" {
		// The deadline a read renews (the person's item waits up to omniPersonMaxHold).
		itemSetData(r, "ttl", int64(ttl.Seconds()))
		if f := omniAdmitPersonItem(app, value, r); f != nil {
			return f
		}
	}
	if app.Save(r) != nil {
		return omniFail("upstream_unavailable")
	}
	if kind == "actor" {
		if f := omniCheckSelfDestination(app, r, now); f != nil {
			return f
		}
	}
	if itemCreated(app, r, now) != nil {
		return omniFail("upstream_unavailable")
	}
	return nil
}

// omniRequestItem is the wire of an ask (request) for a viewer.
func omniRequestItem(app core.App, r *core.Record, viewer string) map[string]any {
	result := r.GetString("result")
	kind, value := itemAddress(r)
	item := omniWithSender(map[string]any{
		"id": r.Id, "request_id": itemRequestID(r), "title": r.GetString("title"), "body": r.GetString("body"),
		"status": askWireState(r.GetString("state")), "result": result, "project_id": r.GetString("project"),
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
