package megamind

import (
	"maps"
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

func omniDeviceSession(app core.App, deviceID, project string, now time.Time, liveOnly, stamped bool) *core.Record {
	agents, err := omniDeviceCandidates(app, deviceID, now)
	logLookup(app, "sessions of a computer", err)
	return omniPickDeviceSession(agents, project, now, liveOnly, stamped)
}

// omniToolSend is send_message. A person gets a message without having a
// session open, in a project (omniPersonProject), and an ask as a tracked
// request.
func omniToolSend(s omniScope, a map[string]any) (any, *omniFailure) {
	if boardAddress(omniArgString(a, "to")) || teamAddress(s.app, omniArgString(a, "to")) != "" || boardReplyTo(s.app, omniArgString(a, "reply_to")) != "" {
		return boardToolMessage(s, a)
	}
	session, f := omniCallerSession(s)
	if f != nil {
		return nil, f
	}
	in := sendInputOf(a)
	in.requestID = s.callID("send", a)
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
	// Files go only to a session of the owner: omniOperatorSend refuses the rest.
	self, attach := omniOperatorSendKind(s, a)
	if in.ask && target.kind == "person" && !attach {
		if f := omniSecretScan([]any{in.title, in.body}, nil); f != nil {
			return nil, f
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
	if speak, _ := omniOperatorGranted(s, "speak"); attach || self && speak {
		return omniOperatorSend(s, in, a, target, self, attach, speak)
	}
	return omniSend(s, in, target)
}

// sendInputOf reads the arguments of send_message and of POST /send. The route
// and the old send name an ask by its title; the tool takes it from the body.
func sendInputOf(a map[string]any) sendInput {
	in := sendInput{to: omniArgString(a, "to"), toSession: omniArgString(a, "to_session"), body: omniArgString(a, "body"),
		project: omniArgString(a, "project"), replyTo: omniArgString(a, "reply_to"), requestID: omniArgString(a, "request_id"), hold: a["hold_when_offline"] == true, human: a["human"] != nil}
	var ask map[string]any
	ask, in.ask = a["ask"].(map[string]any)
	in.title, in.ttlHours = omniArgString(ask, "title"), omniArgInt(ask, "ttl_hours", 0)
	if a["ask"] == true {
		in.ask, in.title = true, omniMCPTitle(in.body)
	}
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
		posted, f := omniChatPostTx(s.app, author, to, in.to, in.body, in.requestID, in.replyTo, in.toSession, in.files)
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
	handle := omniOwnerHandle(app, owner)
	if agent.GetBool("hidden") {
		return omniFrom("agent", handle, "", "")
	}
	return omniFrom("agent", handle, agent.GetString("label"), session)
}

// omniFrom is the author of an item.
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

// Resolve each sender just once per page, never across requests or transactions.
func pageHandles(app core.App) func(string) string {
	handles := map[string]string{}
	return func(session string) string {
		if h, ok := handles[session]; ok {
			return h
		}
		h := omniHandleOfSession(app, session)
		if h != "" {
			handles[session] = h
		}
		return h
	}
}

// omniHandleOfSession is the handle of the person a session belongs to.
func omniHandleOfSession(app core.App, sessionID string) string {
	if sessionID == "" {
		return ""
	}
	agent, err := sessionFind(app, sessionID)
	if err != nil {
		return ""
	}
	return omniOwnerHandle(app, agent.GetString("owner"))
}

func omniOwnerHandle(app core.App, id string) string {
	owner, err := app.FindRecordById("users", id)
	if err != nil {
		return ""
	}
	return omniChatHandleOf(app, owner)
}

// Fields common to an inbox post, a conversation and the mentions feed.
func omniChatFields(r *core.Record, data map[string]any) map[string]any {
	from := omniFrom(omniArgString(data, "author_kind"), omniArgString(data, "author_name"), omniArgString(data, "author_label"),
		r.GetString("from_session"), r.GetString("project"))
	attachments := omniChatStoredAttachments(r)
	return omniWithSender(map[string]any{
		"id": r.Id, "from": from, "body": r.GetString("body"), "created_at": omniStamp(r.GetDateTime("created").Time()),
		// Always present, even for text: clients detect attachment support by this key.
		"attachments": attachments.items(),
		// The body was generated from attachment names, not typed.
		"body_placeholder": attachments.placeholder(r),
	}, r.GetString("from_person"), r.GetString("via"))
}

// omniReadConversation reads one conversation: a channel, a person (DM) or the
// messages exchanged with one session.
func omniReadConversation(s omniScope, agent *core.Record, with, since string, limit int) (map[string]any, *omniFailure) {
	target, f := omniResolveToRead(s, with)
	if f != nil {
		return nil, f
	}
	if target.kind == "channel" || target.kind == "person" {
		channel := Tenant(s.app)
		self, other := "#"+channel, "#"+channel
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
		records, f := omniReadChatRecords(s.app, channel, since, limit)
		if f != nil {
			return nil, f
		}
		items := make([]map[string]any, 0, len(records))
		var sent []any
		pending := map[string]map[string]any{}
		for _, record := range records {
			item := omniChatFields(record, itemData(record))
			item["kind"], item["to"] = "message", self
			if record.GetString("from_person") == s.user.Id {
				item["to"] = other
				sent = append(sent, record.Id)
				pending[record.Id] = item
			}
			items = append(items, item)
		}
		// Only the sender sees held hints. Check the visible page in one query.
		if len(sent) > 0 {
			var woken []string
			err := s.app.DB().Select("item").Distinct(true).From("receipts").
				Where(dbx.In("item", sent...)).AndWhere(dbx.NewExp("session != ''")).Column(&woken)
			logLookup(s.app, "woken sessions", err)
			for _, id := range woken {
				delete(pending, id)
			}
			for _, item := range pending {
				item["held"], item["held_reason"] = true, "Nenhuma sessão foi acordada; a mensagem está salva na conversa."
			}
		}
		return map[string]any{"items": items}, nil
	}
	if target.kind != "session" {
		return nil, omniFail("invalid_request") // a device is not a conversation
	}
	return omniReadSessionThread(s, agent.GetString("session_id"), target.agent.GetString("session_id"), limit, since)
}

// omniReadSessionThread is the direct exchange between two sessions: messages
// and asks, in both directions, oldest first.
func omniReadSessionThread(s omniScope, self, other string, limit int, since string) (map[string]any, *omniFailure) {
	params := dbx.Params{"me": self, "them": other}
	filter := "place = '' && (kind = 'message' || kind = 'ask') && ((from_session = {:me} && to_session = {:them}) || (from_session = {:them} && to_session = {:me}))"
	visible := dbx.NewExp("json_extract(items.data, '$.update') IS NULL")
	records, f := omniFindPage(s.app, filter, params, visible, since, limit, false)
	if f != nil {
		return nil, f
	}
	oauthReader := s.device.GetString("source") == "oauth"
	handle := pageHandles(s.app)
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
		from := r.GetString("from_session")
		author := omniFrom("agent", handle(from), itemDataString(r, "from_label"), from)
		item := map[string]any{"id": r.Id, "kind": r.GetString("kind"), "from": author,
			"to": omniAddress(kind, value), "body": r.GetString("body"), "created_at": omniStamp(at)}
		if r.GetString("kind") == itemAsk {
			item["ask"] = map[string]any{"title": r.GetString("title"), "status": askWireState(r.GetString("state"))}
		} else {
			author["project_id"] = r.GetString("project")
		}
		omniWithSender(item, r.GetString("from_person"), r.GetString("via"))
		if value == self {
			omniWithSelf(item, r.GetString("from_person"), s.user.Id)
		}
		items = append(items, omniDirectAttachmentItems(item, r))
	}
	return map[string]any{"items": items}, nil
}

// omniSinceFilter bounds a page by an id visible in this conversation or an
// RFC3339 instant. Mentions page backwards, conversations page forwards.
func omniSinceFilter(app core.App, since, filter string, params dbx.Params, backwards bool) (dbx.Expression, *omniFailure) {
	op := " > "
	if backwards {
		op = " < "
	}
	if omniRecordID.MatchString(since) {
		lookup := maps.Clone(params)
		lookup["since_id"] = since
		record, err := app.FindFirstRecordByFilter(omniItems, "("+filter+") && id = {:since_id}", lookup)
		if err != nil {
			return nil, omniFail("not_found")
		}
		// IDs are random. Break same-millisecond ties by insertion order.
		cursor := dbx.Params{"since": record.GetString("created"), "since_id": since}
		return dbx.NewExp("(items.created, items.rowid)"+op+"({:since}, (SELECT rowid FROM items WHERE id = {:since_id}))", cursor), nil
	}
	at, err := time.Parse(time.RFC3339, since)
	if err != nil {
		return nil, omniFail("invalid_request")
	}
	return dbx.NewExp("items.created"+op+"{:since}", dbx.Params{"since": omniDate(at)}), nil
}

// omniFindPage selects the newest items without a cursor. A conversation
// reads oldest first even on that initial page; mentions stay newest first.
func omniFindPage(app core.App, filter string, params dbx.Params, visible dbx.Expression, since string, limit int, backwards bool) ([]*core.Record, *omniFailure) {
	if since != "" {
		bound, f := omniSinceFilter(app, since, filter, params, backwards)
		if f != nil {
			return nil, f
		}
		visible = dbx.And(visible, bound)
	}
	collection, err := app.FindCachedCollectionByNameOrId(omniItems)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	resolver := core.NewRecordFieldResolver(app, collection, nil, true)
	expr, err := search.FilterData(filter).BuildExpr(resolver, params)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	direction := " ASC"
	if backwards || since == "" {
		direction = " DESC"
	}
	q := app.RecordQuery(collection).Where(dbx.And(expr, visible)).OrderBy("[[items.created]]"+direction, "items.rowid"+direction)
	if err := resolver.UpdateQuery(q); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if limit > 0 {
		q.Limit(int64(limit))
	}
	records := []*core.Record{}
	if err := q.All(&records); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if !backwards && since == "" {
		slices.Reverse(records)
	}
	return records, nil
}
