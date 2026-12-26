package megamind

import (
	"slices"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/search"
)

// Sending to any address, and reading a conversation back.

// omniWoke is the wake list of a direct address: a session that is working or
// idle stops and reads; a closed one leaves the message in its box.
func omniWoke(agent *core.Record, now time.Time) []map[string]any {
	woke := []map[string]any{}
	if agent != nil && omniSessionStatus(agent, now) != "closed" && !omniChatIsDesktop(agent) {
		woke = append(woke, map[string]any{"session_id": agent.GetString("session_id"), "label": agent.GetString("label")})
	}
	return woke
}

func omniDeviceCandidates(app core.App, deviceID string, now time.Time) ([]*core.Record, error) {
	return app.FindRecordsByFilter("mm_agents", "device = {:d} && last_seen >= {:since} && hidden = false", "-last_seen,id", 0, 0,
		dbx.Params{"d": deviceID, "since": omniDate(now.Add(-omniIdleWindow))})
}

func omniPickDeviceSession(agents []*core.Record, project string, now time.Time, liveOnly, stamped bool) *core.Record {
	for _, agent := range agents {
		if project != "" && agent.GetString("project") != project {
			continue
		}
		if stamped && !omniEligibleInboxSession(agent, now) {
			continue
		}
		if !omniChatIsDesktop(agent) && !agent.GetBool("closed") && (!liveOnly || omniSessionStatus(agent, now) != "closed") {
			return agent
		}
	}
	return nil
}

func omniDeviceSession(app core.App, deviceID, project string, now time.Time, liveOnly, stamped bool) *core.Record {
	agents, _ := omniDeviceCandidates(app, deviceID, now)
	return omniPickDeviceSession(agents, project, now, liveOnly, stamped)
}

// omniSendTool is send_message. A person gets a message without having a
// session open, in a project (omniPersonProject), and an ask as a tracked
// request.
func omniSendTool(s omniScope, a map[string]any) (any, *omniFailure) {
	if boardAddress(omniArgString(a, "to")) || boardReplyTo(s.app, omniArgString(a, "reply_to")) != "" {
		return boardToolMessage(s, a)
	}
	session, f := omniCallerSession(s, a)
	if f != nil {
		return nil, f
	}
	in := sendInputOf(a)
	if in.requestID == "" {
		in.requestID = omniDerivedRequestID(s.device.Id, "send", a, time.Now())
	}
	target, f := omniResolve(s, in.to)
	if f != nil {
		return nil, omniV8AddressMiss(s, "to", in.to, f)
	}
	project, sender := in.project, ""
	in.project = ""
	from, unknown := omniSession(s, session)
	if in.from = from; unknown == nil {
		sender = in.ownProject(s)
	}
	if target.kind == "person" {
		in.hold = true
		if in.replyTo == "" { // a reply follows its thread
			if in.project, f = omniPersonProject(s.app, sender, target.user.Id, project); f != nil {
				return nil, f
			}
		}
	}
	if unknown != nil {
		return nil, unknown
	}
	if in.ask && target.kind == "person" {
		if f := omniSecretScan([]any{in.title, in.body}, nil); f != nil {
			return nil, f
		}
		if in.project == omniHomeProject {
			in.project = ""
		}
		kind, value := target.address()
		in.to = omniAddress(kind, value)
		r, replayed, f := askCreate(s, in, kind, value)
		if f != nil {
			return nil, f
		}
		item := omniRequestItem(s.app, r, s.user.Id)
		item["delivery"], item["replayed"], item["kind"] = itemDelivery(s.app, r, time.Now()), replayed, "request"
		return item, nil
	}
	if self, attach := omniOperatorSendKind(s, a); attach || self && omniOperatorGranted(s, "speak") {
		return omniOperatorSend(s, in, a, target, self, attach)
	}
	return omniSend(s, in, target)
}

// sendInputOf reads the arguments of send_message and of POST /send.
func sendInputOf(a map[string]any) sendInput {
	in := sendInput{to: omniArgString(a, "to"), toSession: omniArgString(a, "to_session"), body: omniArgString(a, "body"),
		project: omniArgString(a, "project_id"), replyTo: omniArgString(a, "reply_to"), requestID: omniArgString(a, "request_id"), hold: a["hold_when_offline"] == true, human: a["human"] != nil}
	var ask map[string]any
	ask, in.ask = a["ask"].(map[string]any)
	in.title, in.ttlHours = omniArgString(ask, "title"), omniArgInt(ask, "ttl_hours", 0)
	return in
}

// omniSend delivers in to target. A nil target is still to be resolved.
func omniSend(s omniScope, in sendInput, target *omniTarget) (any, *omniFailure) {
	if in.from.GetBool("hidden") && !in.private {
		return nil, omniFail("forbidden")
	}
	if in.human {
		// The old desktop's typed ingress (off on every hub): refused.
		return nil, omniFail("invalid_request")
	}
	if !in.operator && !in.private {
		if f := omniSecretScan([]any{in.to, in.title, in.body}, in.files); f != nil {
			return nil, f
		}
	}
	now := time.Now()
	// Request/direct refs use the direct-message store even when the caller
	// supplied a person address. Chat refs keep their chat wire.
	if in.replyTo != "" {
		if parent := omniLegacyReplyParent(s.app, in.replyTo); parent != nil {
			if in.ask || in.toSession != "" {
				return nil, omniFail("invalid_request")
			}
			r, f := messageCreate(s, in, "", "", parent)
			if f != nil {
				return nil, f
			}
			kind, value := itemAddress(r)
			if kind == "session" && omniVisibleRequestSession(s.app, value, s.user.Id) == "" {
				kind, value = "actor", r.GetString("to_person")
			}
			descriptor := map[string]any{"kind": kind}
			if target, f := omniResolve(s, omniAddress(kind, value)); f == nil {
				descriptor = target.descriptor(s.app)
			}
			delivery := itemDelivery(s.app, r, now)
			return omniSent(r.Id, descriptor, omniDeliveryWoke(delivery), delivery), nil
		}
	}
	if target == nil {
		var f *omniFailure
		if target, f = omniResolve(s, in.to); f != nil {
			return nil, f
		}
	}
	if in.toSession != "" && (target.kind != "person" || in.ask) {
		return nil, omniFail("invalid_request")
	}
	session := in.session()
	if target.kind == "session" && target.agent.GetString("session_id") == session {
		return nil, omniChatSelfSessionFailure()
	}
	project := in.from.GetString("project")
	if in.private || in.project == omniHomeProject {
		project = ""
	} else if in.project != "" {
		project = in.project
	}
	if target.kind == "channel" && in.ask {
		return nil, omniFail("invalid_request") // a channel has nobody to answer
	}
	descriptor := target.descriptor(s.app)
	if !in.ask && (target.kind == "channel" || target.kind == "person") {
		author := omniChatAuthor{user: s.user, device: s.device, kind: "agent", session: session,
			label: in.from.GetString("label"), project: project, requireOpenDM: !in.hold}
		to := Tenant(s.app)
		if target.kind == "person" {
			to = "actor:pb:" + target.user.Id
		}
		posted, f := omniChatPostFiles(s.app, author, to, in.to, in.body, in.requestID, in.replyTo, in.toSession, in.files)
		if f != nil {
			return nil, f
		}
		woke := []map[string]any{}
		for _, raw := range posted["woken"].([]map[string]any) {
			woke = append(woke, map[string]any{"session_id": raw["session_id"], "label": raw["label"]})
		}
		return omniSent(posted["message_id"], descriptor, woke, posted["delivery"]), nil
	}
	kind, value := target.address()
	var r *core.Record
	var f *omniFailure
	if in.ask {
		in.project = "" // the session's own
		r, _, f = askCreate(s, in, kind, value)
	} else {
		r, f = messageCreate(s, in, kind, value, nil)
	}
	if f != nil {
		return nil, f
	}
	delivery := itemDelivery(s.app, r, now)
	woke := omniDeliveryWoke(delivery)
	switch stored, _ := itemAddress(r); {
	case target.kind == "person" || stored == "actor":
	case target.kind == "device":
		woke = omniWoke(omniDeviceSession(s.app, target.deviceID, project, now, false, false), now)
	case len(woke) == 0 || woke[0]["session_id"] == value:
		woke = omniWoke(target.agent, now)
	}
	return omniSent(r.Id, descriptor, woke, delivery), nil
}

func omniDeliveryWoke(delivery map[string]any) []map[string]any {
	out := []map[string]any{}
	if id := omniArgString(delivery, "session_id"); id != "" {
		out = append(out, map[string]any{"session_id": id, "label": delivery["session_label"]})
	}
	return out
}

// omniSent is the answer of a send.
func omniSent(id any, descriptor map[string]any, woke []map[string]any, delivery any) map[string]any {
	return map[string]any{"id": id, "to": descriptor, "woke": woke, "held": len(woke) == 0, "delivery": delivery}
}

// --- read --------------------------------------------------------------

func omniOwnedSessionFrom(app core.App, session, owner string) map[string]any {
	if session == "" || owner == "" {
		return nil
	}
	agent, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s} && owner = {:u}", dbx.Params{"s": session, "u": owner})
	if err != nil {
		return nil
	}
	handle := omniHandleOfSession(app, session)
	if agent.GetBool("hidden") {
		return omniFrom("agent", handle, "", "")
	}
	return omniFrom("agent", handle, agent.GetString("label"), session)
}

// omniFrom is the author of an item, in the v6 vocabulary.
func omniFrom(kind, handle, label, session string, project ...string) map[string]any {
	out := map[string]any{"kind": kind}
	if len(project) > 0 {
		out["project_id"] = project[0]
	}
	if handle != "" {
		out["handle"] = handle
	}
	if kind == "agent" && label == "" && len(session) >= 6 {
		label = "…" + session[len(session)-6:]
	}
	if label != "" {
		out["label"] = label
	}
	if session != "" {
		out["session_id"] = session
	}
	return out
}

// omniHandleOfSession is the handle of the person a session belongs to.
func omniHandleOfSession(app core.App, sessionID string) string {
	if sessionID == "" {
		return ""
	}
	agent, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionID})
	if err != nil {
		return ""
	}
	owner, err := app.FindRecordById("users", agent.GetString("owner"))
	if err != nil {
		return ""
	}
	return omniChatHandleOf(app, owner)
}

// omniChatItem converts a chat message (inbox wake or conversation) to a v6 item.
func omniChatItem(app core.App, item map[string]any, recipient string) map[string]any {
	to := "#" + Tenant(app)
	if channel, _ := item["channel"].(string); channel != Tenant(app) {
		to = recipient
	}
	id := item["id"]
	if messageID, ok := item["message_id"]; ok {
		id = messageID
	}
	authorKind, _ := item["author_kind"].(string)
	attachments, _ := item["attachments"].([]map[string]any)
	if attachments == nil {
		attachments = []map[string]any{}
	}
	placeholder, _ := item["body_placeholder"].(bool)
	out := map[string]any{"id": id, "kind": "message", "attachments": attachments,
		"from":             omniFrom(authorKind, omniArgString(item, "author_name"), omniArgString(item, "author_label"), omniArgString(item, "author_session"), omniArgString(item, "project")),
		"to":               to,
		"body":             item["body"],
		"body_placeholder": placeholder,
		"created_at":       item["created_at"]}
	if item["held"] == true {
		out["held"], out["held_reason"] = true, item["held_reason"]
	}
	return omniCopySender(out, item)
}

// omniReadConversation reads one conversation: a channel, a person (DM) or the
// messages exchanged with one session.
func omniReadConversation(s omniScope, agent *core.Record, with string, args map[string]any) (any, *omniFailure) {
	target, f := omniResolveToRead(s, with)
	if f != nil {
		return nil, f
	}
	session := agent.GetString("session_id")
	limit := omniArgInt(args, "limit", omniChatReadDefault)
	if target.kind == "channel" || target.kind == "person" {
		channel := Tenant(s.app)
		self, other := "", ""
		if target.kind == "person" {
			channel = omniChatDM(s.user.Id, target.user.Id)
			directory := omniChatHandleIndex(s.app, omniChatDirectoryUsers(s.app))
			address := func(id string) string {
				if handle := directory[id]; handle != "" {
					return "@" + handle
				}
				return "actor:pb:" + id
			}
			self, other = address(s.user.Id), address(target.user.Id)
		}
		records, f := omniReadChatRecords(s.app, channel, omniArgString(args, "since"), limit)
		if f != nil {
			return nil, f
		}
		chatItems, f := omniChatConversationItems(s.app, s.user.Id, records)
		if f != nil {
			return nil, f
		}
		items := make([]map[string]any, 0, len(records))
		for i, record := range records {
			recipient := self
			if record.GetString("from_person") == s.user.Id {
				recipient = other
			}
			items = append(items, omniChatItem(s.app, chatItems[i], recipient))
		}
		return map[string]any{"items": items}, nil
	}
	if target.kind != "session" {
		return nil, omniFail("invalid_request") // a device is not a conversation
	}
	return omniReadSessionThread(s, session, target.agent.GetString("session_id"), limit, omniArgString(args, "since"))
}

// omniReadSessionThread is the direct exchange between two sessions: messages
// and asks, in both directions, oldest first.
func omniReadSessionThread(s omniScope, self, other string, limit int, since string) (any, *omniFailure) {
	params := dbx.Params{"me": self, "them": other}
	filter := "place = '' && (kind = 'message' || kind = 'ask') && ((from_session = {:me} && to_session = {:them}) || (from_session = {:them} && to_session = {:me}))"
	var page dbx.Expression = dbx.NewExp("json_extract(items.data, '$.update') IS NULL")
	if since != "" {
		bound, f := omniSinceFilter(s.app, since, filter, params)
		if f != nil {
			return nil, f
		}
		page = dbx.And(page, bound)
	}
	records, err := omniFindPage(s.app, filter, page, since == "", limit, params)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if since == "" {
		slices.Reverse(records)
	}
	oauthReader := s.device.GetString("source") == "oauth"
	items := make([]map[string]any, 0, len(records))
	for _, r := range records {
		at := r.GetDateTime("created").Time()
		kind, value := itemAddress(r)
		if oauthReader && r.GetString("kind") == itemMessage && value == self {
			// What a personal agent reads is read.
			if err := receiptRead(s.app, r.Id, s.user.Id, self, time.Now()); err != nil {
				return nil, omniFail("upstream_unavailable")
			}
		}
		item := map[string]any{"id": r.Id, "kind": "message",
			"from": omniFrom("agent", omniHandleOfSession(s.app, r.GetString("from_session")), itemDataString(r, "from_label"), r.GetString("from_session"), r.GetString("project")),
			"to":   omniAddress(kind, value), "body": r.GetString("body"), "created_at": omniStamp(at)}
		if r.GetString("kind") == itemAsk {
			item["kind"] = "ask"
			item["from"] = omniFrom("agent", omniHandleOfSession(s.app, r.GetString("from_session")), itemDataString(r, "from_label"), r.GetString("from_session"))
			item["ask"] = map[string]any{"title": r.GetString("title"), "status": askWireState(r.GetString("state"))}
		}
		omniWithSender(item, r.GetString("from_person"), r.GetString("via"))
		if value == self {
			omniWithSelf(item, r.GetString("from_person"), s.user.Id)
		}
		items = append(items, omniDirectAttachmentItems(item, r))
	}
	return map[string]any{"items": items}, nil
}

// omniSinceFilter bounds a conversation page after `since`: an item id of
// this conversation, or an RFC3339 instant. Pages follow (created, rowid):
// ids are random, so rows of the same millisecond keep their insertion order.
func omniSinceFilter(app core.App, since, filter string, params dbx.Params) (dbx.Expression, *omniFailure) {
	if omniRecordID.MatchString(since) {
		lookup := dbx.Params{"since_id": since}
		for key, value := range params {
			lookup[key] = value
		}
		record, err := app.FindFirstRecordByFilter(omniItems, "("+filter+") && id = {:since_id}", lookup)
		if err != nil {
			return nil, omniFail("not_found")
		}
		cursor := dbx.Params{"since": record.GetDateTime("created").String(), "since_id": since}
		return dbx.NewExp("([[items.created]] > {:since} OR ([[items.created]] = {:since} AND items.rowid > (SELECT rowid FROM {{items}} WHERE id = {:since_id})))", cursor), nil
	}
	at, err := time.Parse(time.RFC3339, since)
	if err != nil {
		return nil, omniFail("invalid_request")
	}
	return dbx.NewExp("[[items.created]] > {:since}", dbx.Params{"since": omniDate(at)}), nil
}

// omniFindPage is FindRecordsByFilter on items ordered by (created, rowid):
// the PocketBase filter selects the conversation, page is the keyset bound.
func omniFindPage(app core.App, filter string, page dbx.Expression, newestFirst bool, limit int, params dbx.Params) ([]*core.Record, error) {
	collection, err := app.FindCachedCollectionByNameOrId(omniItems)
	if err != nil {
		return nil, err
	}
	resolver := core.NewRecordFieldResolver(app, collection, nil, true)
	expr, err := search.FilterData(filter).BuildExpr(resolver, params)
	if err != nil {
		return nil, err
	}
	direction := " ASC"
	if newestFirst {
		direction = " DESC"
	}
	q := app.RecordQuery(collection).AndWhere(expr).OrderBy("[[items.created]]"+direction, "items.rowid"+direction)
	if page != nil {
		q.AndWhere(page)
	}
	if err := resolver.UpdateQuery(q); err != nil {
		return nil, err
	}
	if limit > 0 {
		q.Limit(int64(limit))
	}
	records := []*core.Record{}
	return records, q.All(&records)
}
