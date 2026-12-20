package megamind

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Posts in a place: the company channel, a DM (place dm:<a>:<b>, addressed to
// the partner), a private room, a Space. A post is an item with a place; the
// people it wakes (the DM partner, the mentioned) get a receipt, and their
// session is chosen by the one routing function when they read.

// omniChatMembers are the people of a DM place, or ok=false for another place.
func omniChatMembers(place string) (string, string, bool) {
	rest, ok := strings.CutPrefix(place, "dm:")
	if !ok {
		return "", "", false
	}
	a, b, ok := strings.Cut(rest, ":")
	return a, b, ok
}

func omniChatChannelMember(message *core.Record, owner string) bool {
	place := message.GetString("place")
	if privOwner, ok := omniPrivateRoomOwner(place); ok {
		return owner != "" && owner == privOwner
	}
	if place == omniChatChannel() {
		return true
	}
	a, b, ok := omniChatMembers(place)
	return ok && owner != "" && (a == owner || b == owner)
}

func omniChatMessageVisible(app core.App, message *core.Record, userID string) bool {
	if message == nil || !omniChatChannelMember(message, userID) {
		return false
	}
	if room := itemDataString(message, "room_id"); room != "" {
		ok, err := omniRoomFollowable(app, room, userID)
		if err != nil || !ok {
			return false
		}
	}
	return true
}

// omniChatMessageItem is a post as the conversation and the App see it.
func omniChatMessageItem(r *core.Record) map[string]any {
	mentions := []string{}
	if list, ok := itemData(r)["mentions"].([]any); ok {
		for _, m := range list {
			if s, ok := m.(string); ok {
				mentions = append(mentions, s)
			}
		}
	}
	session := r.GetString("from_session")
	return omniWithSender(map[string]any{
		"from": omniFrom(itemDataString(r, "author_kind"), itemDataString(r, "author_name"), itemDataString(r, "author_label"), session, r.GetString("project")),
		"id":   r.Id, "channel": r.GetString("place"), "author_kind": itemDataString(r, "author_kind"),
		"author_name": itemDataString(r, "author_name"), "author_label": itemDataString(r, "author_label"),
		"author_session": session, "project": r.GetString("project"),
		"body": r.GetString("body"), "mentions": mentions, "reply_to": r.GetString("reply_to"),
		// Always present (empty when the message is pure text): a client detects
		// attachment support by this key.
		"attachments": omniChatAttachmentItems(r),
		// The body was generated from the attachment names, not typed.
		"body_placeholder": omniChatBodyIsPlaceholder(r),
		"request_id":       r.GetString("client_id"),
		"created_at":       omniStamp(r.GetDateTime("created").Time()),
	}, r.GetString("from_person"), r.GetString("via"))
}

func omniChatSelfSessionFailure() *omniFailure {
	return &omniFailure{Code: "invalid_request", Message: "The destination cannot be the sending session itself."}
}

// omniChatPost is the one write path of posts: the MCP tool, the App route
// and the person route go through it, so the wake rules cannot drift apart.
func omniChatPost(app core.App, author omniChatAuthor, to, input, body, requestID, replyTo, toSession string) (map[string]any, *omniFailure) {
	return omniChatPostFiles(app, author, to, input, body, requestID, replyTo, toSession, nil)
}

func omniChatPostFiles(app core.App, author omniChatAuthor, to, input, body, requestID, replyTo, toSession string, attachments []*omniChatAttachment, guards ...func(core.App) *omniFailure) (map[string]any, *omniFailure) {
	var out map[string]any
	err := app.RunInTransaction(func(tx core.App) error {
		for _, guard := range guards {
			if f := guard(tx); f != nil {
				return f
			}
		}
		var failure *omniFailure
		out, failure = omniChatPostTx(tx, author, to, input, body, requestID, replyTo, toSession, attachments)
		if failure != nil {
			return failure
		}
		return nil
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	return out, nil
}

func omniChatPostTx(app core.App, author omniChatAuthor, to, input, body, requestID, replyTo, toSession string, attachments []*omniChatAttachment) (map[string]any, *omniFailure) {
	if f := directoryCheckUser(app, author.user.Id); f != nil {
		return nil, f
	}
	if author.device != nil {
		if f := directoryCheckDeviceWrite(app, author.user, author.device); f != nil {
			return nil, f
		}
	}
	if author.stamp == nil {
		if f := omniSecretScan(body, attachments); f != nil {
			return nil, f
		}
	}
	var channel string
	var partner *core.Record
	if author.space != "" {
		if _, f := joinedSpace(app, author.space, author.user.Id); f != nil {
			return nil, f
		}
		channel = "space:" + author.space
	} else {
		var f *omniFailure
		channel, partner, f = omniChatTarget(app, author.user, to, input, toSession != "")
		if f != nil {
			return nil, f
		}
	}
	if room := author.stamp.chatRoom(); channel == omniChatChannel() && room != "" {
		roomRec, err := app.FindFirstRecordByFilter("mm_projects", "key = {:k}", dbx.Params{"k": room})
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// Not a catalog room: the post stays on the group channel.
		case err != nil:
			return nil, omniFail("upstream_unavailable")
		default:
			if privOwner := roomRec.GetString("private_owner"); privOwner != "" {
				if privOwner != author.user.Id {
					return nil, omniFail("not_found")
				}
				channel = omniPrivateRoomChannel(privOwner, room)
			}
		}
	}
	var direct, ownerCopy *core.Record
	if toSession != "" {
		if !omniUUID.MatchString(toSession) || partner == nil {
			return nil, omniFail("invalid_request")
		}
		var err error
		direct, err = app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": toSession})
		if err != nil {
			return nil, omniLookupMiss("session", toSession)
		}
		if direct.GetBool("hidden") {
			return nil, omniFail("not_found")
		}
		if direct.GetString("owner") != partner.Id {
			return nil, omniFail("forbidden")
		}
		if toSession == author.session {
			return nil, omniChatSelfSessionFailure()
		}
		if omniChatIsDesktop(direct) {
			return nil, &omniFailure{Code: "invalid_request", Message: "to_session must name an agent session, not the desktop app."}
		}
	}
	if requestID != "" {
		if existing, err := itemByClient(app, author.user.Id, requestID); err == nil && existing.GetString("place") != "" {
			return omniChatReplay(app, existing, author.user.Id)
		}
	}
	if author.requireOpenDM && partner != nil && direct == nil {
		online, err := omniPersonOnline(app, partner.Id, time.Now())
		if err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		if !online {
			label := (&omniTarget{kind: "person", user: partner}).descriptor(app)["label"].(string)
			return nil, &omniFailure{Code: "no_active_session", Message: label + " has no open session; use delegate_task to leave it in their inbox."}
		}
	}
	if f := omniChatCheckRate(app, author.user.Id); f != nil {
		return nil, f
	}
	mentions := omniChatParseMentions(omniPartsMentionText(author.stamp, body))
	names := make([]string, 0, len(attachments))
	for _, attachment := range attachments {
		names = append(names, attachment.name)
	}
	if body == "" && len(names) > 0 {
		// Old clients and notifications read only the body: never leave it empty.
		body = omniChatPlaceholderBody(names)
	}
	message, err := itemNew(app, itemMessage)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	message.Set("place", channel)
	message.Set("from_person", author.user.Id)
	if author.device != nil {
		message.Set("from_device", author.device.Id)
	}
	message.Set("via", omniSenderVia(author.device))
	message.Set("from_session", author.session)
	message.Set("project", author.project)
	itemSetData(message, "author_kind", author.kind, "author_name", omniChatHandleOf(app, author.user), "author_label", author.label,
		"mentions", omniChatHandles(mentions), "room_routed", true)
	if partner != nil {
		message.Set("to_person", partner.Id)
	} else if owner, ok := omniPrivateRoomOwner(channel); ok {
		message.Set("to_person", owner)
	}
	if author.stamp != nil && author.stamp.privateOrigin != "" {
		itemSetData(message, "private_session", author.stamp.privateOrigin, "author_label", nil)
		message.Set("from_session", "")
	}
	message.Set("body", body)
	message.Set("client_id", requestID)
	omniStoreDirectAttachments(message, attachments)
	if replyTo != "" {
		parent, err := itemFind(app, replyTo)
		if err != nil || parent.GetString("place") != channel {
			return nil, omniFail("not_found") // never reply across channels
		}
		message.Set("reply_to", replyTo)
		message.Set("thread", omniReplyThread(parent))
		// A reply in a thread a personal session opened returns to that
		// session: from the partner it asked, or from its own owner.
		if row := omniLivePersonalSession(app, parent.GetString("from_session"), time.Now()); row != nil && direct == nil {
			switch {
			case partner != nil && row.GetString("owner") == partner.Id:
				direct = row
				message.Set("to_session", row.GetString("session_id"))
			case row.GetString("owner") == author.user.Id && row.GetString("session_id") != author.session:
				ownerCopy = row
				itemSetData(message, "copy_session", row.GetString("session_id"))
			}
		}
	}
	if direct != nil {
		message.Set("to_session", direct.GetString("session_id"))
	}
	omniStoreStamp(message, author.stamp)
	if partner != nil && direct == nil {
		if f := omniAdmitPersonItem(app, partner.Id, message); f != nil {
			return nil, f
		}
	}
	message.Set("expires_at", time.Now().Add(omniChatTTL))
	if err := app.Save(message); err != nil {
		// A concurrent replay of the same (author, request_id) loses the unique
		// index race; the contract still promises the replay.
		if requestID != "" {
			if existing, err := itemByClient(app, author.user.Id, requestID); err == nil {
				return omniChatReplay(app, existing, author.user.Id)
			}
		}
		return nil, omniFail("upstream_unavailable")
	}
	if author.space != "" || author.stamp != nil && author.stamp.suppressWake {
		omniChatEvents(app, message, nil)
		return omniChatResponse(app, message, []map[string]any{}), nil
	}
	woken, err := omniChatWake(app, message, author, partner, mentions, direct, ownerCopy)
	if err != nil {
		return nil, omniCommandError(err)
	}
	return omniChatResponse(app, message, woken), nil
}

// omniChatReplay answers a repeated (author, request_id) post with the stored
// message while the author may still see it.
func omniChatReplay(app core.App, existing *core.Record, author string) (map[string]any, *omniFailure) {
	if !omniChatMessageVisible(app, existing, author) {
		return nil, omniFail("not_found")
	}
	return omniChatResponse(app, existing, nil), nil
}

// omniChatResponse describes a post; woken == nil means the message already
// existed and the woken sessions are read back from its receipts.
func omniChatResponse(app core.App, message *core.Record, woken []map[string]any) map[string]any {
	replayed := woken == nil
	if replayed {
		woken = omniChatWokenOf(app, message)
	}
	delivery := omniChatDelivery(app, woken)
	if message.GetString("place") != omniChatChannel() && message.GetString("to_person") != "" && message.GetString("to_person") != message.GetString("from_person") {
		now := time.Now()
		if message.GetString("to_session") == "" {
			a, _ := itemPersonSession(app, message, message.GetString("to_person"), now)
			delivery = omniPersonDelivery(a, now)
			if a == nil {
				omniWithHeldReason(app, delivery, message.GetString("to_person"), message.GetString("project"))
			}
		}
	}
	return map[string]any{"message_id": message.Id, "channel": message.GetString("place"),
		"woken": woken, "held": delivery["state"] == "held", "replayed": replayed, "delivery": delivery}
}

// omniChatWokenOf lists the sessions a stored post was bound to.
func omniChatWokenOf(app core.App, message *core.Record) []map[string]any {
	woken := []map[string]any{}
	for _, rc := range receiptsOf(app, message.Id) {
		if rc.Session == "" {
			continue
		}
		item := map[string]any{"handle": "", "session_id": rc.Session, "label": ""}
		if agent, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": rc.Session}); err == nil {
			if agent.GetBool("hidden") {
				continue
			}
			item["label"] = agent.GetString("label")
			if owner, err := app.FindRecordById("users", agent.GetString("owner")); err == nil {
				item["handle"] = omniChatHandleOf(app, owner)
			}
		}
		woken = append(woken, item)
	}
	return woken
}

// A receipt names a representative session: prefer one that can process the
// post now, then one that is working.
func omniChatDelivery(app core.App, woken []map[string]any) map[string]any {
	result := map[string]any{"state": "held"}
	now := time.Now()
	for _, wake := range woken {
		a, _ := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": wake["session_id"]})
		d := omniDelivery(a, now)
		if d["state"] == "live" {
			return d
		}
		if result["state"] == "held" && d["state"] == "queued" {
			result = d
		}
	}
	return result
}

// omniChatWake writes the receipts of the people a post reaches: the DM
// partner (or the addressed session), and the people it mentions. The session
// is bound now when the routing function has one; otherwise it is chosen when
// they read.
func omniChatWake(app core.App, message *core.Record, author omniChatAuthor, partner *core.Record, mentions []omniChatMention, direct, ownerCopy *core.Record) ([]map[string]any, error) {
	type target struct {
		user    *core.Record
		session *core.Record
	}
	targets := []target{}
	seen := map[string]bool{}
	add := func(user, session *core.Record) {
		if user == nil || seen[user.Id] || !omniChatChannelMember(message, user.Id) {
			return
		}
		seen[user.Id] = true
		targets = append(targets, target{user, session})
	}
	add(partner, direct)
	if direct == nil && partner == nil {
		for _, mention := range mentions {
			if user, f := omniChatUserByHandle(app, mention.handle); f == nil && user.Id != author.user.Id {
				add(user, nil)
			}
		}
	}
	if ownerCopy != nil {
		// The owner's own answer in the thread also reaches the personal
		// session that opened it.
		seen[author.user.Id] = false
		add(author.user, ownerCopy)
	}
	woken := []map[string]any{}
	now := time.Now()
	accepted := 0
	for _, t := range targets {
		if accepted >= omniChatExplicitMax {
			break
		}
		a := t.session
		if a == nil {
			var err error
			// A mention in the company channel without a project is a notice
			// in the app: no session of any project takes it.
			if !(partner == nil && message.GetString("place") == omniChatChannel() && omniUnscopedProject(message.GetString("project"))) {
				a, err = itemPersonSession(app, message, t.user.Id, now)
				if err != nil {
					return nil, err
				}
			}
		} else if !a.GetBool("hidden") && (a.GetBool("closed") || a.GetDateTime("last_seen").Time().Before(now.Add(-omniRecentWindow))) {
			return nil, omniFail("no_active_session")
		}
		session := ""
		if a != nil {
			session = a.GetString("session_id")
			var pending int
			_ = app.DB().NewQuery(`SELECT count(*) FROM receipts rc JOIN items m ON m.id = rc.item WHERE rc.session = {:s} AND rc.read_at = '' AND m.place != ''`).
				Bind(dbx.Params{"s": session}).Row(&pending)
			if pending >= omniChatWakeQueue {
				// An agent is told to wait; a person's own post is kept,
				// unbound, for the recipient's next session.
				if author.kind != "human" {
					return nil, omniFail("rate_limited")
				}
				a, session = nil, ""
			}
		}
		if err := receiptEnsure(app, message.Id, t.user.Id, session); err != nil {
			return nil, err
		}
		accepted++
		if a != nil && !a.GetBool("hidden") {
			woken = append(woken, map[string]any{"handle": omniChatHandleOf(app, t.user), "session_id": session, "label": a.GetString("label")})
		}
	}
	omniChatEvents(app, message, targets2users(targets, func(t target) *core.Record { return t.user }))
	for _, t := range targets {
		if t.session == nil && t.user.Id != author.user.Id {
			if err := omniEnsureWakeSession(app, message, t.user.Id, now); err != nil {
				app.Logger().Warn("megamind spawn failed", "item", message.Id, "error", err)
			}
		}
	}
	return woken, nil
}

func targets2users[T any](list []T, user func(T) *core.Record) []*core.Record {
	out := make([]*core.Record, 0, len(list))
	for _, t := range list {
		out = append(out, user(t))
	}
	return out
}

// omniChatEvents writes the event of a post: push hints for the devices of
// the people it reaches and for the App streams of the place's members, and
// the feed rows (a DM, a mention, a Space post).
func omniChatEvents(app core.App, message *core.Record, recipients []*core.Record) {
	author := message.GetString("from_person")
	from := map[string]any{"from_id": author, "from_name": itemDataString(message, "author_name"), "from_kind": itemDataString(message, "author_kind"),
		"from_session": omniVisibleSession(app, message.GetString("from_session"))}
	place := message.GetString("place")
	members := []string{}
	if id, ok := strings.CutPrefix(place, "space:"); ok {
		data := map[string]any{"space_id": id, "message_id": message.Id}
		for k, v := range from {
			data[k] = v
		}
		if s, f := spaceRecord(app, id); f == nil {
			data["space_name"] = omniTruncateRunes(s.GetString("name"), omniEventTitle)
			members = s.GetStringSlice("members")
		}
		eventAppend(app, itemEvent{Kind: "space.post", Item: message.Id, Place: place, Data: data})
	}
	// The App streams of the place's members.
	audience := []string{}
	if owner, ok := omniPrivateRoomOwner(place); ok {
		audience = append(audience, "c:"+owner)
	} else if a, b, ok := omniChatMembers(place); ok {
		audience = append(audience, "c:"+a, "c:"+b)
	} else if len(members) > 0 {
		for _, m := range members {
			audience = append(audience, "c:"+m)
		}
	} else if place == omniChatChannel() {
		audience = append(audience, "c:*")
	}
	eventAppend(app, itemEvent{Item: message.Id, Audience: audience, Hint: "person_chat"})
	for _, user := range recipients {
		if user.Id == author {
			continue
		}
		kind := "mention"
		if _, _, ok := omniChatMembers(place); ok {
			kind = "direct"
		}
		data := map[string]any{"kind": kind, "id": message.Id, "room": firstNonEmpty(itemDataString(message, "room_id"), message.GetString("project")), "from_self": false}
		for k, v := range from {
			data[k] = v
		}
		hints := []string{"p:" + user.Id}
		if rc, ok := receiptOf(app, message.Id, user.Id); ok && rc.Session != "" {
			if a, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": rc.Session}); err == nil {
				hints = append(hints, "d:"+a.GetString("device"))
			}
		}
		for _, d := range omniRequestDevices(app, nil, user.Id) {
			hints = append(hints, "d:"+d)
		}
		eventAppend(app, itemEvent{Kind: "inbox.message", Item: message.Id, Place: placeOfSpace(place), Audience: hints, Hint: "chat", Data: data})
	}
}

func placeOfSpace(place string) string {
	if strings.HasPrefix(place, "space:") {
		return place
	}
	return ""
}

// omniChatConversationItems shapes a page of posts; the author's own posts
// that woke nobody say so.
func omniChatConversationItems(app core.App, sender string, records []*core.Record) ([]map[string]any, *omniFailure) {
	items := make([]map[string]any, 0, len(records))
	for _, record := range records {
		item := omniChatMessageItem(record)
		if record.GetString("from_person") == sender {
			woke := false
			for _, rc := range receiptsOf(app, record.Id) {
				if rc.Session != "" {
					woke = true
					break
				}
			}
			if !woke {
				item["held"] = true
				item["held_reason"] = "Nenhuma sessão foi acordada; a mensagem está salva na conversa."
			}
		}
		items = append(items, item)
	}
	return items, nil
}

// omniReadChatRecords pages one place, newest last (since = after that post).
func omniReadChatRecords(app core.App, channel, since string, limit int, viewer ...string) ([]*core.Record, *omniFailure) {
	filter, params := "place = {:c}", dbx.Params{"c": channel}
	if len(viewer) > 0 {
		filter += omniHiddenRoomsFilter(app, viewer[0], params)
	}
	var page dbx.Expression
	if since != "" {
		bound, f := omniSinceFilter(app, since, filter, params)
		if f != nil {
			return nil, f
		}
		page = bound
	}
	if channel == omniChatChannel() {
		hidePrivate := dbx.NewExp("(COALESCE(json_extract(items.data, '$.room_id'), '') = '' OR json_extract(items.data, '$.room_id') NOT IN (SELECT key FROM mm_projects WHERE private_owner != ''))")
		if page != nil {
			page = dbx.And(page, hidePrivate)
		} else {
			page = hidePrivate
		}
	}
	records, err := omniFindPage(app, filter, page, since == "", limit, params)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if since == "" {
		slices.Reverse(records)
	}
	return records, nil
}

// omniEnsureWakeSession asks a person's desktop to open a session when a post
// for them has no session to take it.
func omniEnsureWakeSession(app core.App, message *core.Record, recipient string, now time.Time) error {
	if recipient == "" || message.GetString("from_person") == recipient {
		return nil
	}
	project := message.GetString("project")
	if message.GetString("place") == omniChatChannel() && omniUnscopedProject(project) {
		return nil
	}
	if taker, err := itemPersonSession(app, message, recipient, now); err != nil || taker != nil {
		return err
	}
	title := "Megamind"
	if name := itemDataString(message, "author_name"); name != "" {
		title = "Megamind: " + name
	}
	_, _, err := directoryQueueInboxOpenFor(app, recipient, project, title, message.Id, now)
	return err
}

// omniChatCheckRate checks the post quota before multipart parsing can read
// or spill files.
func omniChatCheckRate(app core.App, userID string) *omniFailure {
	var recent int
	err := app.DB().NewQuery("SELECT count(*) FROM items WHERE from_person = {:u} AND place != '' AND created >= {:since}").
		Bind(dbx.Params{"u": userID, "since": omniDate(time.Now().Add(-time.Minute))}).Row(&recent)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	if recent >= omniChatPostsPerMin {
		return omniFail("rate_limited")
	}
	return nil
}

// omniLivePersonalSession is the personal session identity session, while it
// still receives replies (omniDeadAgentSession).
func omniLivePersonalSession(app core.App, session string, now time.Time) *core.Record {
	if session == "" {
		return nil
	}
	a, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session})
	if err != nil || !omniPersonalSessionRow(a) || omniDeadAgentSession(app, a, now) {
		return nil
	}
	return a
}

func omniChatReplyTarget(s omniScope, r *core.Record) (string, *omniFailure) {
	if !omniChatMessageVisible(s.app, r, s.user.Id) {
		return "", omniFail("not_found")
	}
	ch := r.GetString("place")
	if ch == omniChatChannel() {
		return "#" + omniChatChannel(), nil
	} else if _, ok := omniPrivateRoomOwner(ch); ok {
		return "#" + omniChatChannel(), nil
	}
	a, b, ok := omniChatMembers(ch)
	other := a
	if other == s.user.Id {
		other = b
	}
	if !ok || other == "" {
		return "", omniFail("not_found")
	}
	return "actor:pb:" + other, nil
}
