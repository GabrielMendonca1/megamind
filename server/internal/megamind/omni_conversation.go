package megamind

import (
	"slices"
	"sort"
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
func omniChatAddress(target *omniTarget) string {
	if target.kind == "channel" {
		return omniChatChannel()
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
	if v, ok := args["v7"].(map[string]any); ok {
		return omniToolV7Send(s, v, attachments)
	}
	agent, f := omniSession(s, omniArgString(args, "session_id"))
	if f != nil {
		return nil, f
	}
	if agent.GetBool("hidden") && (s.v7 == nil || s.v7.privateOrigin != agent.GetString("session_id")) {
		return nil, omniFail("forbidden")
	}
	if args["human"] != nil {
		if args["human"] != true || len(attachments) > 0 {
			return nil, omniFail("invalid_request")
		}
		var f *omniFailure
		s.v7, f = omniDesktopHuman(s, agent, args)
		if f != nil {
			return nil, f
		}
	}
	if s.v7 == nil {
		if f := omniLegacyScan(args, attachments); f != nil {
			return nil, f
		}
	}
	// Request/direct refs use the direct-message store even when a legacy
	// caller supplied a person address. Chat refs keep their chat wire.
	var parent *core.Record
	if s.v7 != nil {
		parent = s.v7.replyParent
	} else if reply := omniArgString(args, "reply_to"); reply != "" {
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
	if s.v7 != nil && s.v7.room != "" {
		project = s.v7.room
	}
	if explicit := omniArgString(args, "project_id"); explicit != "" && s.v7 == nil {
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
		case "person":
			if hold || s.v7 != nil {
				break
			}
			if len(attachments) != 0 {
				return nil, omniFail("invalid_request")
			}
			// Keep the v5 approval shape for old clients; it is already approved.
			action := omniArgString(ask, "action")
			if action == "" {
				action = "other"
			}
			approval, f := omniToolApprovalRequest(s, map[string]any{"session_id": session, "action": action,
				"summary": title, "detail": body, "request_id": requestID, "approver": target.user.Id})
			if f != nil {
				return nil, f
			}
			result := omniSent(approval, descriptor, []map[string]any{})
			result["authority"], result["approvers"] = "self", []string{}
			result["notice"] = "approvals disabled"
			return result, nil
		}
		create := map[string]any{"from_session": session, "to": to,
			"title": title, "body": body, "request_id": requestID}
		if hours, ok := ask["ttl_hours"].(float64); ok {
			create["ttl_hours"] = hours
		}
		address := omniTargetAddress(target)
		request, f := omniRequestCreateFiles(s, create, address, attachments)
		if f != nil {
			return nil, f
		}
		return omniSent(request, descriptor, omniSendWoke(s.app, request, target, project, now, s.v7 != nil && s.v7.parts != nil)), nil
	}

	switch target.kind {
	case "channel", "person":
		author := omniChatAuthor{user: s.user, device: s.device, kind: "agent", session: session,
			label: agent.GetString("label"), project: project, v7: s.v7, requireOpenDM: !hold && s.v7 == nil}
		posted, f := omniChatPostFiles(s.app, author, omniChatAddress(target), to, body, requestID, omniArgString(args, "reply_to"), omniArgString(args, "to_session"), attachments)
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
	address := omniTargetAddress(target)
	sent, f := omniSendMessageFiles(s, message, address, attachments)
	if f != nil {
		return nil, f
	}
	return omniSent(sent, descriptor, omniSendWoke(s.app, sent, target, project, now, s.v7 != nil && s.v7.parts != nil)), nil
}

// omniTargetAddress is the v5 address of a session/device target.
func omniTargetAddress(target *omniTarget) string {
	if target.kind == "person" {
		return omniChatAddress(target)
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
func omniChatItem(item map[string]any, recipient string) map[string]any {
	to := "#" + omniChatChannel()
	if channel, _ := item["channel"].(string); channel != omniChatChannel() {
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

// omniInboxItem converts one v5 inbox entry to a v6 item. kinds: message
// (message/chat), ask (request), reply (request update), decision (approval).
func omniInboxItem(app core.App, entry map[string]any, self string) map[string]any {
	kind, _ := entry["kind"].(string)
	switch kind {
	case "control", "task":
		return entry
	case "chat":
		return omniCopyInboxMetadata(omniChatItem(entry, self), entry)
	case "message":
		return omniCopyInboxMetadata(omniCopySender(map[string]any{"id": entry["id"], "kind": "message",
			"from": omniFrom("agent", omniHandleOfSession(app, omniArgString(entry, "from_session")),
				omniArgString(entry, "from_label"), omniArgString(entry, "from_session"), omniArgString(entry, "project_id")),
			"to": self, "body": entry["body"], "created_at": entry["created_at"]}, entry), entry)
	case "request":
		return omniCopyInboxMetadata(omniCopySender(map[string]any{"id": entry["id"], "kind": "ask",
			"from": omniFrom("agent", omniHandleOfSession(app, omniArgString(entry, "from_session")),
				omniArgString(entry, "from_label"), omniArgString(entry, "from_session")),
			"to": self, "body": entry["body"], "created_at": entry["created_at"],
			"ask": map[string]any{"title": entry["title"], "status": entry["status"]}}, entry), entry)
	case "request_update":
		from := omniFrom("agent", omniHandleOfSession(app, omniArgString(entry, "handled_by_session")), "", omniArgString(entry, "handled_by_session"))
		if attested, ok := entry["from"].(map[string]any); ok {
			from = attested
		} else if omniArgString(entry, "handled_by_session") == "" && omniArgString(entry, "handled_by_name") != "" {
			handle := ""
			if user, err := app.FindRecordById("users", omniArgString(entry, "handled_by")); err == nil {
				handle = omniChatHandleOf(app, user)
			}
			// The legacy inbox item does not carry reply_via. Match its status
			// and handler so a concurrent transition cannot relabel this reply.
			// Only a confirmed device reply is an agent; anything else keeps the
			// human attribution that predates reply_via.
			kind := "human"
			if reply, err := app.FindFirstRecordByFilter("mm_requests", "id = {:id} && status = {:status} && handled_by = {:handler}",
				dbx.Params{"id": entry["id"], "status": entry["status"], "handler": entry["handled_by"]}); err == nil && reply.GetString("reply_via") == "device" {
				kind = "agent"
			}
			from = omniFrom(kind, handle, omniArgString(entry, "handled_by_name"), "")
		}
		return omniCopyInboxMetadata(omniCopySender(map[string]any{"id": entry["id"], "kind": "reply",
			"from": from,
			"to":   self, "body": entry["result"], "created_at": entry["created_at"],
			"ask": map[string]any{"title": entry["title"], "status": entry["status"]}}, entry), entry)
	case "approval_decision":
		item := map[string]any{"id": entry["id"], "kind": "decision",
			"from": omniFrom("human", omniArgString(entry, "decided_by_name"), "", ""),
			"to":   self, "body": entry["note"], "created_at": entry["created_at"],
			"ask": map[string]any{"title": entry["summary"], "status": entry["status"]}}
		if entry["status"] == "approved" && entry["decision_kind"] == "self" {
			item["from"] = omniFrom("system", omniArgString(entry, "decided_by_name"), "", "")
			item["auto_approved"] = true
		}
		return item
	}
	return nil
}

func omniToolRead(s omniScope, args map[string]any) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "session_id"))
	if f != nil {
		return nil, f
	}
	session := agent.GetString("session_id")
	cursor, confirmed := args["cursor"].(string)
	if with := omniArgString(args, "with"); with != "" {
		if confirmed {
			return nil, omniFail("invalid_request")
		}
		return omniReadConversation(s, agent, with, args)
	}
	if !omniChatIsDesktop(agent) {
		mode, err := omniRouting(s.app)
		if err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		if mode == omniRoutingV7 && agent.GetString("agent_protocol") == "v7" {
			if !confirmed || cursor != "" {
				return nil, omniFail("invalid_request")
			}
			return omniToolIntake(s, agent, args)
		}
	}

	if cursor != "" {
		receipt, f := omniDecodeReceipt(s, session, cursor)
		if f != nil {
			return nil, f
		}
		if _, f := omniAckReceipt(s, agent, receipt); f != nil {
			return nil, f
		}
	}
	limit := min(omniArgInt(args, "limit", omniInboxPageSize), omniAckBatch)
	entries, f := omniInboxEntries(s, agent, limit, false)
	if f != nil {
		return nil, f
	}
	items := make([]map[string]any, 0, len(entries))
	receipt := make([]omniReceiptEntry, 0, len(entries))
	ids := make([]any, 0, len(entries))
	for _, entry := range entries {
		if item := omniInboxItem(s.app, entry, session); item != nil {
			for _, field := range []string{"to_kind", "project", "routed"} {
				if v, ok := entry[field]; ok {
					item[field] = v
				}
			}
			omniWithLabelFields(s.app, item, entry, s.user.Id)
			if omniArgReadKinds(args["kinds"]) && entry["chat_kind"] == "channel" {
				item["kind"] = "channel"
			}
			items = append(items, item)
			receipt = append(receipt, omniReceiptItem(entry))
			ids = append(ids, entry["id"])
		}
	}
	if confirmed && len(ids) > 0 && s.device.GetString("source") == "oauth" {
		// The Duet reads through the broker, which only returns the cursor
		// to the client: what it was given counts as read.
		if _, f := omniToolAcknowledge(s, map[string]any{"session_id": session, "ids": ids}); f != nil {
			s.app.Logger().Warn("omni oauth read ack failed", "session_id", session, "error", f.Code)
		}
	}
	if !confirmed {
		// Without cursor the v6 contract of old clients holds: reading is the
		// delivery receipt, acknowledged by ID, and the answer is only items.
		if len(ids) > 0 {
			if _, f := omniToolAcknowledge(s, map[string]any{"session_id": session, "ids": ids}); f != nil {
				s.app.Logger().Warn("omni inbox auto-ack failed", "session_id", session, "error", f.Code)
			}
		}
		return map[string]any{"items": items}, nil
	}
	out := map[string]any{"items": items, "cursor": omniEncodeReceipt(s, session, receipt)}
	if !omniChatIsDesktop(agent) {
		if held := omniHeldForProjects(s.app, agent.GetString("owner"), time.Now()); len(held) > 0 {
			out["waiting_for_project"] = held
		}
	}
	return out, nil
}

// omniReadConversation reads one conversation: a channel, a person (DM) or the
// messages exchanged with one session.
func omniReadConversation(s omniScope, agent *core.Record, with string, args map[string]any) (any, *omniFailure) {
	target, f := omniResolve(s, with)
	if f != nil {
		return nil, f
	}
	session := agent.GetString("session_id")
	limit := omniArgInt(args, "limit", omniChatReadDefault)
	if target.kind == "channel" || target.kind == "person" {
		channel := omniChatChannel()
		self, other := "", ""
		if target.kind == "person" {
			channel = omniChatDM(s.user.Id, target.user.Id)
			directory := omniChatHandleIndex(omniChatDirectoryUsers(s.app))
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
			if record.GetString("author") == s.user.Id {
				recipient = other
			}
			items = append(items, omniChatItem(chatItems[i], recipient))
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
	filter := "((from_session = {:me} && to_kind = 'session' && to_value = {:them}) || (from_session = {:them} && to_kind = 'session' && to_value = {:me}))"
	tables := []string{"mm_messages", "mm_requests"}
	page := func(string) dbx.Expression { return nil }
	if since != "" {
		var f *omniFailure
		page, f = omniSinceFilter(s.app, since, filter, params, tables...)
		if f != nil {
			return nil, f
		}
	}
	type entry struct {
		at   time.Time
		item map[string]any
	}
	entries := []entry{}
	label := func(sessionID, fallback string) map[string]any {
		return omniFrom("agent", omniHandleOfSession(s.app, sessionID), fallback, sessionID)
	}
	read := func(table string) ([]*core.Record, *omniFailure) {
		predicate := filter
		if table == "mm_requests" {
			predicate = "(" + filter + ") && board_state = ''"
		}
		records, err := omniFindPage(s.app, table, predicate, page(table), since == "", limit, params)
		if err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		if since == "" {
			slices.Reverse(records)
		}
		return records, nil
	}
	delivery := func(item map[string]any, r *core.Record) map[string]any {
		if r.GetString("to_value") == self {
			omniWithSelf(item, r.GetString("from_owner"), s.user.Id)
		}
		return omniDirectAttachmentItems(item, r)
	}
	messages, f := read(tables[0])
	if f != nil {
		return nil, f
	}
	oauthReader := s.device.GetString("source") == "oauth"
	for _, r := range messages {
		if oauthReader && r.GetString("to_kind") == "session" && r.GetString("to_value") == self && r.GetDateTime("acked_at").IsZero() {
			// What the Duet reads through the broker is read.
			now := time.Now()
			r.Set("acked_at", now)
			if r.GetDateTime("delivered_at").IsZero() {
				r.Set("delivered_at", now)
			}
			if err := s.app.Save(r); err != nil {
				return nil, omniFail("upstream_unavailable")
			}
		}
		at := r.GetDateTime("created").Time()
		entries = append(entries, entry{at, delivery(omniWithSender(map[string]any{"id": r.Id, "kind": "message",
			"from": omniFrom("agent", omniHandleOfSession(s.app, r.GetString("from_session")), r.GetString("from_label"), r.GetString("from_session"), r.GetString("project")),
			"to":   omniAddress(r.GetString("to_kind"), r.GetString("to_value")),
			"body": r.GetString("body"), "created_at": omniStamp(at)}, r.GetString("from_owner"), r.GetString("from_via")), r)})
	}
	requests, f := read(tables[1])
	if f != nil {
		return nil, f
	}
	for _, r := range requests {
		at := r.GetDateTime("created").Time()
		entries = append(entries, entry{at, delivery(omniWithSender(map[string]any{"id": r.Id, "kind": "ask",
			"from": label(r.GetString("from_session"), r.GetString("from_label")),
			"to":   omniAddress(r.GetString("to_kind"), r.GetString("to_value")),
			"body": r.GetString("body"), "created_at": omniStamp(at),
			"ask": map[string]any{"title": r.GetString("title"), "status": r.GetString("status")}}, r.GetString("from_owner"), r.GetString("from_via")), r)})
	}
	// Each table arrives oldest first in insertion order, messages before
	// asks: a stable sort on the timestamp keeps the (created, table, rowid)
	// order the cursor in omniSinceFilter pages by.
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].at.Before(entries[j].at) })
	if len(entries) > limit {
		if since == "" {
			entries = entries[len(entries)-limit:]
		} else {
			entries = entries[:limit]
		}
	}
	items := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		items = append(items, e.item)
	}
	return map[string]any{"items": items}, nil
}

// An ID cursor must belong to this conversation. RFC3339 cursors remain
// exclusive timestamps; continue with the last returned ID to break ties.
//
// Pages follow (created, table, rowid): PocketBase ids are random, so rows
// written in the same millisecond keep their SQLite insertion order instead.
// The rowid of the cursor is resolved when the page is read, never exposed.
// The returned function gives the condition for each of the tables.
func omniSinceFilter(app core.App, since, filter string, params dbx.Params, tables ...string) (func(table string) dbx.Expression, *omniFailure) {
	if omniRecordID.MatchString(since) {
		lookup := dbx.Params{"since_id": since}
		for key, value := range params {
			lookup[key] = value
		}
		for owner, table := range tables {
			record, err := app.FindFirstRecordByFilter(table, "("+filter+") && id = {:since_id}", lookup)
			if err != nil {
				continue
			}
			at := record.GetDateTime("created").String()
			return func(table string) dbx.Expression {
				cursor := dbx.Params{"since": at, "since_id": since}
				switch index := slices.Index(tables, table); {
				case index < owner:
					return dbx.NewExp("[["+table+".created]] > {:since}", cursor)
				case index > owner:
					return dbx.NewExp("[["+table+".created]] >= {:since}", cursor)
				}
				return dbx.NewExp("([["+table+".created]] > {:since} OR ([["+table+".created]] = {:since} AND "+
					table+".rowid > (SELECT rowid FROM {{"+table+"}} WHERE id = {:since_id})))", cursor)
			}, nil
		}
		return nil, omniFail("not_found")
	}
	at, err := time.Parse(time.RFC3339, since)
	if err != nil {
		return nil, omniFail("invalid_request")
	}
	cursor := dbx.Params{"since": omniDate(at)}
	return func(table string) dbx.Expression {
		return dbx.NewExp("[["+table+".created]] > {:since}", cursor)
	}, nil
}

// omniFindPage is FindRecordsByFilter ordered by (created, rowid): the
// PocketBase filter selects the conversation, page is the raw keyset bound.
func omniFindPage(app core.App, table, filter string, page dbx.Expression, newestFirst bool, limit int, params dbx.Params) ([]*core.Record, error) {
	collection, err := app.FindCachedCollectionByNameOrId(table)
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
	q := app.RecordQuery(collection).AndWhere(expr).
		OrderBy("[["+table+".created]]"+direction, table+".rowid"+direction)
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
