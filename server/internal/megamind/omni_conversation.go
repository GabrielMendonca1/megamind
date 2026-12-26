package megamind

import (
	"slices"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/search"
)

// v6 send/read: one message surface over the v5 tables. `send` picks the v5
// write path from the resolved address, `read` turns the v5 inbox and the v5
// conversations into the same item shape.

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
	return app.FindRecordsByFilter("mm_agents", "device = {:d} && last_seen >= {:since} && hidden = false && directory_spawn_target !~ 'team:%'", "-last_seen,id", 0, 0,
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

func omniFindDeviceSession(app core.App, deviceID, project string, now time.Time, liveOnly, stamped bool) (*core.Record, error) {
	agents, err := omniDeviceCandidates(app, deviceID, now)
	if err != nil {
		return nil, err
	}
	return omniPickDeviceSession(agents, project, now, liveOnly, stamped), nil
}

func omniDeviceSession(app core.App, deviceID, project string, now time.Time, liveOnly, stamped bool) *core.Record {
	agent, _ := omniFindDeviceSession(app, deviceID, project, now, liveOnly, stamped)
	return agent
}

// omniChatAddress is how a resolved channel/person target is handed to the v5
// chat: the group channel by name, a person by actor address, so a partner
// without an addressable handle is still reachable.
func omniChatAddress(app core.App, target *omniTarget) string {
	if target.kind == "channel" {
		return Tenant(app)
	}
	return "actor:pb:" + target.user.Id
}

func omniToolSend(s omniScope, args map[string]any) (any, *omniFailure) {
	if self, attach := omniOperatorSendKind(s, args); attach || (self && omniOperatorGranted(s, "speak")) {
		return omniOperatorSend(s, args, self, attach)
	}
	return omniToolSendFiles(s, args, nil)
}

func omniToolSendFiles(s omniScope, args map[string]any, attachments []*omniChatAttachment) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "session_id"))
	if f != nil {
		return nil, f
	}
	if agent.GetBool("hidden") && (s.stamp == nil || s.stamp.privateOrigin != agent.GetString("session_id")) {
		return nil, omniFail("forbidden")
	}
	if args["human"] != nil {
		// The old desktop's typed ingress (off on every hub): refused.
		return nil, omniFail("invalid_request")
	}
	if s.stamp == nil {
		if f := omniSecretScan(args, attachments); f != nil {
			return nil, f
		}
	}
	// Request/direct refs use the direct-message store even when a legacy
	// caller supplied a person address. Chat refs keep their chat wire.
	var parent *core.Record
	if reply := omniArgString(args, "reply_to"); reply != "" {
		parent = omniLegacyReplyParent(s.app, reply)
	}
	if parent != nil {
		if args["ask"] != nil || omniArgString(args, "to_session") != "" {
			return nil, omniFail("invalid_request")
		}
		message := map[string]any{"from_session": agent.GetString("session_id"), "body": args["body"],
			"request_id": args["request_id"], "reply_to": parent.Id}
		sent, f := omniSendMessageFiles(s, message, "", attachments)
		if f != nil {
			return nil, f
		}
		item := sent.(map[string]any)
		descriptor := map[string]any{"kind": item["to_kind"]}
		if target, f := omniResolve(s, omniArgString(item, "to")); f == nil {
			descriptor = target.descriptor(s.app)
		}
		return omniSent(sent, descriptor, omniDeliveryWoke(item)), nil
	}
	to := omniArgString(args, "to")
	target, f := omniResolve(s, to)
	if f != nil {
		return nil, f
	}
	if omniArgString(args, "to_session") != "" && (target.kind != "person" || args["ask"] != nil) {
		return nil, omniFail("invalid_request")
	}
	ask, asking := args["ask"].(map[string]any)
	hold, _ := args["hold_when_offline"].(bool)
	now := time.Now()
	session := agent.GetString("session_id")
	project := agent.GetString("project")
	if s.stamp != nil && s.stamp.room != "" {
		project = s.stamp.room
	}
	if explicit := omniArgString(args, "project_id"); explicit != "" && s.stamp == nil {
		// Set by v8 send for a person (omniPersonProjectArg); home is none.
		project = explicit
		if explicit == omniHomeProject {
			project = ""
		}
	}
	if agent.GetBool("hidden") {
		project = ""
	}
	if target.kind == "session" && target.agent.GetString("session_id") == session {
		return nil, omniChatSelfSessionFailure()
	}
	body, requestID := omniArgString(args, "body"), omniArgString(args, "request_id")
	descriptor := target.descriptor(s.app)

	if asking {
		title := omniArgString(ask, "title")
		switch target.kind {
		case "channel":
			return nil, omniFail("invalid_request") // a channel has nobody to answer
		}
		create := map[string]any{"from_session": session, "to": to,
			"title": title, "body": body, "request_id": requestID}
		if hours, ok := ask["ttl_hours"].(float64); ok {
			create["ttl_hours"] = hours
		}
		address := omniTargetAddress(s.app, target)
		request, f := omniRequestCreateFiles(s, create, address, attachments)
		if f != nil {
			return nil, f
		}
		return omniSent(request, descriptor, omniSendWoke(s.app, request, target, project, now, s.stamp != nil && s.stamp.parts != nil)), nil
	}

	switch target.kind {
	case "channel", "person":
		author := omniChatAuthor{user: s.user, device: s.device, kind: "agent", session: session,
			label: agent.GetString("label"), project: project, stamp: s.stamp, requireOpenDM: !hold && s.stamp == nil}
		posted, f := omniChatPostFiles(s.app, author, omniChatAddress(s.app, target), to, body, requestID, omniArgString(args, "reply_to"), omniArgString(args, "to_session"), attachments)
		if f != nil {
			return nil, f
		}
		woke := []map[string]any{}
		for _, raw := range posted["woken"].([]map[string]any) {
			woke = append(woke, map[string]any{"session_id": raw["session_id"], "label": raw["label"]})
		}
		return map[string]any{"id": posted["message_id"], "to": descriptor, "woke": woke, "held": len(woke) == 0, "delivery": posted["delivery"]}, nil
	}
	message := map[string]any{"from_session": session, "to": to,
		"body": body, "request_id": requestID}
	if reply := omniArgString(args, "reply_to"); reply != "" {
		message["reply_to"] = reply
	}
	address := omniTargetAddress(s.app, target)
	sent, f := omniSendMessageFiles(s, message, address, attachments)
	if f != nil {
		return nil, f
	}
	return omniSent(sent, descriptor, omniSendWoke(s.app, sent, target, project, now, s.stamp != nil && s.stamp.parts != nil)), nil
}

// omniTargetAddress is the v5 address of a session/device target.
func omniTargetAddress(app core.App, target *omniTarget) string {
	if target.kind == "person" {
		return omniChatAddress(app, target)
	}
	if target.kind == "device" {
		return "device:" + target.deviceID
	}
	return target.agent.GetString("session_id")
}

// Actor sends already carry their per-item winner, with hidden IDs removed.
func omniSendWoke(app core.App, item any, target *omniTarget, project string, now time.Time, stamped bool) []map[string]any {
	payload, _ := item.(map[string]any)
	if target.kind == "person" || payload["to_kind"] == "actor" {
		return omniDeliveryWoke(payload)
	}
	if target.kind == "device" {
		return omniWoke(omniDeviceSession(app, target.deviceID, project, now, stamped, stamped), now)
	}
	if delivery, _ := payload["delivery"].(map[string]any); omniArgString(delivery, "session_id") != "" && omniArgString(delivery, "session_id") != target.agent.GetString("session_id") {
		// An ended session's item went to its heir: report where it went.
		return omniDeliveryWoke(payload)
	}
	return omniWoke(target.agent, now)
}

func omniDeliveryWoke(payload map[string]any) []map[string]any {
	out := []map[string]any{}
	delivery, _ := payload["delivery"].(map[string]any)
	if id := omniArgString(delivery, "session_id"); id != "" {
		out = append(out, map[string]any{"session_id": id, "label": delivery["session_label"]})
	}
	return out
}

// omniSent shapes the send response of a v5 message/request/approval payload.
func omniSent(payload any, descriptor map[string]any, woke []map[string]any) map[string]any {
	item, _ := payload.(map[string]any)
	id := item["id"]
	if id == nil {
		id = item["message_id"]
	}
	delivery := item["delivery"]
	if delivery == nil {
		delivery = omniDelivery(nil, time.Now())
	}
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
			item["ask"] = map[string]any{"title": r.GetString("title"), "status": itemWireState(itemAsk, r.GetString("state"))}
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
