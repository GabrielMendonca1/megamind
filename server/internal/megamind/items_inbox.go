package megamind

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// The one read path (docs/design/items.md §2.7). A session's inbox is the
// unread receipts of its person whose item the one routing function lands on
// this session. A read leases each item it offers to the session for a
// minute (a new generation when the holder changes); the cursor of the page
// commits exactly what it offered, so a lease another session took since
// cannot be committed (fenced).

const omniIntakeLease = time.Minute

// A receipt names the exact entries offered: id, kind and the generation.
type omniReceiptEntry struct {
	ID     string `json:"i"`
	Kind   string `json:"k"`
	Status string `json:"s,omitempty"`
	Offer  string `json:"o,omitempty"`
}

// omniReceiptCursorMax is the longest cursor omniEncodeReceipt can emit.
var omniReceiptCursorMax = func() int {
	entries := make([]omniReceiptEntry, omniAckBatch)
	for i := range entries {
		entries[i] = omniReceiptEntry{ID: strings.Repeat("x", 15), Kind: "request_update", Status: "i:9223372036854775807:2147483647", Offer: strings.Repeat("x", 22)}
	}
	raw, _ := json.Marshal(entries)
	return base64.RawURLEncoding.EncodedLen(len(raw)) + 1 + base64.RawURLEncoding.EncodedLen(sha256.Size)
}()

func omniReceiptMAC(s omniScope, session, body string) []byte {
	mac := hmac.New(sha256.New, []byte(s.user.Collection().AuthToken.Secret))
	mac.Write([]byte("megamind/inbox/v1\x00" + s.user.Id + "\x00" + s.device.Id + "\x00" + session + "\x00" + body))
	return mac.Sum(nil)
}

func omniEncodeReceipt(s omniScope, session string, entries []omniReceiptEntry) string {
	if len(entries) == 0 {
		return ""
	}
	raw, _ := json.Marshal(entries) // only strings
	body := base64.RawURLEncoding.EncodeToString(raw)
	return body + "." + base64.RawURLEncoding.EncodeToString(omniReceiptMAC(s, session, body))
}

func omniDecodeReceipt(s omniScope, session, cursor string) ([]omniReceiptEntry, *omniFailure) {
	body, sig, ok := strings.Cut(cursor, ".")
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if !ok || err != nil || !hmac.Equal(got, omniReceiptMAC(s, session, body)) {
		return nil, omniFail("invalid_request")
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	var entries []omniReceiptEntry
	if err != nil || json.Unmarshal(raw, &entries) != nil || len(entries) == 0 || len(entries) > omniAckBatch {
		return nil, omniFail("invalid_request")
	}
	return entries, nil
}

// inboxRow is one candidate of a session's page.
type inboxRow struct {
	ID      string `db:"id"`
	Person  string `db:"person"`
	Created string `db:"created"`
}

// inboxFilter is the SQL of the items routed to agent among its person's
// unread receipts (alias m = items, rc = receipts).
func inboxFilter(s omniScope, agent *core.Record, now time.Time, p dbx.Params) (string, error) {
	session := agent.GetString("session_id")
	p["owner"], p["session"], p["device"], p["now"], p["channel"] = agent.GetString("owner"), session, s.device.Id, omniDate(now), Tenant(s.app)
	p["project"] = agent.GetString("project")
	omniPersonPresenceParams(s.app, p, now)
	// A post's copy for the owner's own personal session that opened its thread.
	routes := []string{"m.to_session = {:session}", "(rc.person = m.from_person AND json_extract(m.data, '$.copy_session') = {:session})"}
	if !agent.GetBool("hidden") && !omniChatIsDesktop(agent) {
		// Device-addressed sends never land in a personal pane.
		branch, err := omniDeviceIntakeBranch(s, agent, now, omniEligibleInboxSession(agent, now))
		if err != nil {
			return "", err
		}
		routes = append(routes, "(m.to_session = '' AND m.to_device = {:device} AND "+branch+")")
	}
	if !omniChatIsDesktop(agent) {
		routes = append(routes, "(m.to_session = '' AND m.to_device = '' AND "+itemWinnerSQL("m", "rc.person")+" = {:session})")
	}
	filter := `rc.person = {:owner} AND rc.read_at = '' AND (m.kind = 'message' OR (m.kind = 'ask' AND m.state IN ('open','accepted')))
 AND (m.expires_at > {:now} OR (m.to_session = '' AND m.to_device = '') OR json_extract(m.data, '$.update') IS NOT NULL)
 AND ` + omniIntakeMemberFilter("m.from_person") + `
 AND (m.place = '' OR m.place = {:channel} OR m.to_person = {:owner} OR m.from_person = {:owner})
 AND (` + strings.Join(routes, " OR ") + ")"
	if !(agent.GetString("agent_protocol") == "v7" && omniAgentHarness(agent.GetString("harness"))) {
		// A stamped instruction is only runnable on the v7 wire.
		filter += " AND NOT (" + omniStampedPartsSQL("m.parts") + ")"
	}
	return filter, nil
}

// inboxCandidates lists the items routed to agent, oldest first.
func inboxCandidates(s omniScope, agent *core.Record, now time.Time, limit int, after string) ([]inboxRow, error) {
	p := dbx.Params{"limit": limit, "after": after}
	filter, err := inboxFilter(s, agent, now, p)
	if err != nil {
		return nil, err
	}
	if after != "" {
		filter += " AND m.created > {:after}"
	}
	var rows []inboxRow
	err = s.app.DB().NewQuery(`SELECT m.id AS id, rc.person AS person, m.created AS created FROM receipts rc JOIN items m ON m.id = rc.item WHERE ` +
		filter + ` ORDER BY m.created, m.id LIMIT {:limit}`).Bind(p).All(&rows)
	return rows, err
}

// inboxLease offers an item to a session: a new generation when the holder
// changes or its lease lapsed. 0 means another session holds it.
func inboxLease(app core.App, item, person, session string, now time.Time) (int64, error) {
	var generation int64
	err := app.DB().NewQuery(`UPDATE receipts SET
  generation = CASE WHEN session != {:session} OR lease_until <= {:now} OR generation = 0 THEN generation + 1 ELSE generation END,
  session = {:session}, lease_until = {:lease}, delivered_at = CASE WHEN delivered_at = '' THEN {:now} ELSE delivered_at END
 WHERE item = {:item} AND person = {:person} AND read_at = '' RETURNING generation`).Bind(dbx.Params{
		"item": item, "person": person, "session": session, "now": omniDate(now), "lease": omniDate(now.Add(omniIntakeLease)),
	}).Row(&generation)
	return generation, err
}

// inboxPage builds a session's page: the items, their receipt entries, and
// (lease=true) leases them.
func inboxPage(s omniScope, agent *core.Record, limit int, lease bool) ([]map[string]any, []omniReceiptEntry, error) {
	now := time.Now()
	rows, err := inboxCandidates(s, agent, now, limit, "")
	if err != nil {
		return nil, nil, err
	}
	session := agent.GetString("session_id")
	items := []map[string]any{}
	receipt := []omniReceiptEntry{}
	for _, row := range rows {
		r, err := itemFind(s.app, row.ID)
		if err != nil {
			continue
		}
		item, kind := inboxRender(s.app, r, agent, row.Person)
		if item == nil {
			continue
		}
		entry := omniReceiptEntry{ID: r.Id, Kind: kind, Status: "i:0:1"}
		if lease {
			generation, err := inboxLease(s.app, r.Id, row.Person, session, now)
			if err != nil {
				return nil, nil, err
			}
			if kindIsPerson(r) && r.GetString("kind") == itemAsk {
				if err := omniRenewPersonDeadline(s.app, r, now, item); err != nil {
					return nil, nil, err
				}
			}
			entry.Status = "i:" + strconv.FormatInt(generation, 10) + ":1"
			item["version"], item["generation"] = 1, generation
		}
		items = append(items, item)
		receipt = append(receipt, entry)
	}
	controls, err := omniControlCommands(s, session, now, limit)
	if err != nil {
		return nil, nil, err
	}
	for _, r := range controls {
		// Only the session owner queues a control: through a granted OAuth
		// client (oauth) or one of the owner's device credentials (device).
		via := "oauth"
		if r.GetString("oauth_client_id") == "" {
			via = "device"
		}
		item := map[string]any{"kind": "control", "action": r.GetString("kind"), "id": r.Id, "command_id": r.Id, "from_via": via, "from_owner_id": r.GetString("actor")}
		omniWithSelf(item, r.GetString("actor"), agent.GetString("owner"))
		if item["action"] == "transcript" {
			for k, v := range omniCommandJSON(r, "args") {
				if k == "limit" || k == "since" {
					item[k] = v
				}
			}
		}
		items = append(items, item)
		receipt = append(receipt, omniReceiptEntry{ID: r.Id, Kind: "control"})
	}
	if len(items) > limit {
		items, receipt = items[:limit], receipt[:limit]
	}
	return items, receipt, nil
}

// omniRenewPersonDeadline: offering a person's ask restarts its answer window.
func omniRenewPersonDeadline(app core.App, r *core.Record, now time.Time, item map[string]any) error {
	if r.GetDateTime("expires_at").Time().After(now) {
		return nil
	}
	ttl := time.Duration(omniArgInt(itemData(r), "ttl", int(omniRequestTTL.Seconds()))) * time.Second
	if ttl <= 0 || ttl > 7*24*time.Hour {
		ttl = omniRequestTTL
	}
	r.Set("expires_at", now.Add(ttl))
	if err := app.SaveNoValidate(r); err != nil {
		return err
	}
	if _, ok := item["expires_at"]; ok {
		item["expires_at"] = omniStamp(r.GetDateTime("expires_at").Time())
	}
	return nil
}

// inboxRender is an item as a session reads it, and its receipt kind.
func inboxRender(app core.App, r *core.Record, agent *core.Record, person string) (map[string]any, string) {
	session := agent.GetString("session_id")
	owner := agent.GetString("owner")
	kind, value := itemAddress(r)
	routed := "direct"
	threaded := r.GetString("kind") == itemMessage && r.GetString("place") == "" && (r.GetString("reply_to") != "" || r.GetString("thread") != "")
	if kind == "actor" && !threaded || r.GetString("place") != "" && kind != "session" {
		routed = "elected"
	}
	var item map[string]any
	receiptKind := "message"
	switch {
	case itemDataString(r, "update") != "":
		ask, err := itemFindKind(app, r.GetString("reply_to"), itemAsk)
		if err != nil {
			return nil, ""
		}
		item = inboxAnswer(app, ask, r, session, owner)
		receiptKind = "request_update"
		kind, value, routed = "session", session, "direct"
	case r.GetString("place") != "":
		item = inboxChat(app, r, session)
		receiptKind = "chat"
	case r.GetString("kind") == itemAsk:
		item = inboxAsk(app, r, session, owner)
		receiptKind = "request"
	default:
		item = inboxMessage(app, r, session, owner)
	}
	if kind == "" {
		kind, value = "actor", person
	}
	item["to_kind"], item["project"], item["routed"] = kind, r.GetString("project"), routed
	item["to"] = omniAddress(kind, value)
	if steer := itemDataString(r, "steer_mode"); steer != "" {
		item["steer"] = map[string]any{"mode": steer}
	}
	{
		// The typed projection a v7 runtime reads (parts, author, thread); an
		// answer projects its ask.
		projected := r
		if receiptKind == "request_update" {
			projected = itemAskOf(app, r)
		}
		message := itemProjection(projected)
		item["message"], item["parts"] = message, message["parts"]
		if repo := message["repo"]; repo != nil {
			item["repo"] = repo
		}
	}
	if r.GetString("from_person") == owner && r.GetString("from_person") != "" && receiptKind != "request_update" {
		item["from_self"] = true
		if (receiptKind == "message" || receiptKind == "chat") && kind == "actor" && !itemOwnerSpoke(r) {
			// The owner's own item from another session wakes only the thread's origin.
			if origin := itemOrigin(app, r, owner); origin != session {
				item["wake"] = false
			}
		}
	}
	entry := map[string]any{"from_owner_name": itemDataString(r, "from_name"), "project_id": r.GetString("project")}
	if receiptKind == "request_update" {
		entry["kind"] = "request_update"
		entry["from_owner_id"] = omniRequestUpdateOwner(itemAskOf(app, r))
	}
	omniWithLabelFields(app, item, entry, owner)
	return item, receiptKind
}

// itemOwnerSpoke: the owner's own words, typed in the App or sent through
// their granted client, reach their sessions as their own input.
func itemOwnerSpoke(r *core.Record) bool {
	var parts []map[string]any
	_ = r.UnmarshalJSONField("parts", &parts)
	for _, part := range parts {
		switch part["provenance"] {
		case "direct_human", "human_prompt", omniOwnerOAuthProvenance:
			return true
		}
	}
	return false
}

func itemOrigin(app core.App, r *core.Record, owner string) string {
	var origin string
	_ = app.DB().NewQuery("SELECT " + itemOriginSQL("m", "{:owner}") + " FROM items m WHERE m.id = {:id}").Bind(dbx.Params{"id": r.Id, "owner": owner}).Row(&origin)
	return origin
}

func itemAskOf(app core.App, answer *core.Record) *core.Record {
	ask, err := itemFindKind(app, answer.GetString("reply_to"), itemAsk)
	if err != nil {
		return answer
	}
	return ask
}

func inboxMessage(app core.App, r *core.Record, session, owner string) map[string]any {
	from := r.GetString("from_session")
	if itemDataString(r, "private_session") != "" {
		from = ""
	}
	item := omniWithSender(map[string]any{"id": r.Id, "kind": "message",
		"from": omniFrom(omniOr(itemDataString(r, "author_kind"), "agent"), omniHandleOfSession(app, r.GetString("from_session")), itemDataString(r, "from_label"), from, r.GetString("project")),
		"to":   session, "body": r.GetString("body"), "created_at": omniStamp(r.GetDateTime("created").Time()), "reply_ref": "direct:" + r.Id},
		r.GetString("from_person"), r.GetString("via"))
	return omniDirectAttachmentItems(item, r)
}

func inboxAsk(app core.App, r *core.Record, session, owner string) map[string]any {
	item := omniWithSender(map[string]any{"id": r.Id, "kind": "ask",
		"from": omniFrom("agent", omniHandleOfSession(app, r.GetString("from_session")), itemDataString(r, "from_label"), omniVisibleRequestSession(app, r.GetString("from_session"), owner)),
		"to":   session, "body": r.GetString("body"), "created_at": omniStamp(r.GetDateTime("created").Time()),
		"ask":       map[string]any{"title": r.GetString("title"), "status": itemWireState(itemAsk, r.GetString("state"))},
		"reply_ref": "request:" + r.Id, "expires_at": omniStamp(r.GetDateTime("expires_at").Time())},
		r.GetString("from_person"), r.GetString("via"))
	if kindIsPerson(r) {
		item["explicit"] = true
	}
	if by := omniVisibleRequestSession(app, itemDataString(r, "inbox_handled_by_session"), owner); by != "" {
		item["handled_by_session"] = by
	}
	return omniDirectAttachmentItems(item, r)
}

// inboxAnswer is the reply to an ask the session sent: labelled with whoever
// answered, never with the asker.
func inboxAnswer(app core.App, ask, answer *core.Record, session, owner string) map[string]any {
	handler := omniVisibleRequestSession(app, ask.GetString("assignee"), owner)
	from := omniFrom("agent", omniHandleOfSession(app, handler), "", handler)
	updater := omniRequestUpdateOwner(ask)
	var attested map[string]any
	if updater == owner && updater != "" {
		attested = omniOwnedSessionFrom(app, ask.GetString("assignee"), owner)
	}
	if attested != nil {
		from = attested
	} else if handler == "" && itemDataString(ask, "handled_by_name") != "" {
		handle := ""
		if user, err := app.FindRecordById("users", itemDataString(ask, "handled_by")); err == nil {
			handle = omniChatHandleOf(app, user)
		}
		// Only a confirmed device reply is an agent; anything else keeps the
		// human attribution.
		kind := "human"
		if itemDataString(ask, "reply_via") == "device" {
			kind = "agent"
		}
		from = omniFrom(kind, handle, itemDataString(ask, "handled_by_name"), "")
	}
	item := map[string]any{"id": ask.Id, "kind": "reply", "from": from, "to": session, "body": ask.GetString("result"),
		"created_at": omniStamp(answer.GetDateTime("created").Time()),
		"ask":        map[string]any{"title": ask.GetString("title"), "status": itemWireState(itemAsk, ask.GetString("state"))},
		"reply_ref":  "request:" + ask.Id, "expires_at": omniStamp(ask.GetDateTime("expires_at").Time())}
	omniWithSelf(item, updater, owner)
	omniWithSender(item, updater, itemDataString(ask, "reply_from_via"))
	if sessionTaskEnd(item, answer); item["body"] == "" && item["note"] != nil {
		item["body"] = item["note"] // an older mm shows only the body
	}
	return omniDirectAttachmentItems(item, ask)
}

// omniRequestUpdateOwner: the last authenticated handler authored the update;
// expiration is a system update.
func omniRequestUpdateOwner(r *core.Record) string {
	if r.GetString("state") == stateExpired {
		return ""
	}
	if owner := itemDataString(r, "reply_from_owner_id"); owner != "" {
		return owner
	}
	return itemDataString(r, "handled_by")
}

func inboxChat(app core.App, r *core.Record, session string) map[string]any {
	item := omniChatMessageItem(r)
	to := "#" + Tenant(app)
	if r.GetString("place") != Tenant(app) {
		to = session
	}
	out := map[string]any{"id": r.Id, "kind": "message", "attachments": item["attachments"],
		"from": item["from"], "to": to, "body": r.GetString("body"), "body_placeholder": item["body_placeholder"],
		"created_at": omniStamp(r.GetDateTime("created").Time()), "reply_ref": "chat:" + r.Id, "explicit": true}
	return omniCopySender(out, item)
}

// omniToolRead reads the caller's inbox (or one conversation with `with`).
// A cursor commits the page it came with before the next page is read.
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
	var ack map[string]any
	if cursor != "" {
		receipt, f := omniDecodeReceipt(s, session, cursor)
		if f != nil {
			return nil, f
		}
		out, f := omniAckReceipt(s, agent, receipt)
		if f != nil {
			return nil, f
		}
		ack, _ = out.(map[string]any)
	}
	limit := min(omniArgInt(args, "limit", omniInboxPageSize), omniAckBatch)
	var items []map[string]any
	var receipt []omniReceiptEntry
	base := s.app
	err := s.app.RunInTransaction(func(tx core.App) error {
		scoped := s
		scoped.app = tx
		current, err := tx.FindRecordById("mm_agents", agent.Id)
		if err != nil {
			return err
		}
		items, receipt, err = inboxPage(scoped, current, limit, true)
		return err
	})
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if len(receipt) > 0 && s.device.GetString("source") == "oauth" && !s.sizing {
		// A personal agent reads through the server, which only returns the cursor
		// to the client: what it was given counts as read.
		if _, f := omniAckReceipt(s, agent, receipt); f != nil {
			s.app.Logger().Warn("omni oauth read ack failed", "session_id", session, "error", f.Code)
		}
	}
	out := map[string]any{"items": items, "cursor": omniEncodeReceipt(s, session, receipt)}
	if !omniChatIsDesktop(agent) {
		if held := omniHeldForProjects(base, agent.GetString("owner"), time.Now()); len(held) > 0 {
			out["waiting_for_project"] = held
		}
	}
	for k, v := range ack {
		out[k] = v
	}
	return out, nil
}

// omniAckReceipt commits the entries of a page: each item is read when this
// session still holds the lease it was offered under.
func omniAckReceipt(s omniScope, agent *core.Record, entries []omniReceiptEntry) (any, *omniFailure) {
	session := agent.GetString("session_id")
	acknowledged, unknown := []string{}, []string{}
	intake := []map[string]any{}
	err := s.app.RunInTransaction(func(tx core.App) error {
		now := time.Now()
		for _, entry := range entries {
			if entry.Kind == "control" {
				scoped := s
				scoped.app = tx
				ok, err := omniControlAck(scoped, entry.ID, session, now)
				if err != nil {
					return err
				}
				if ok {
					acknowledged = append(acknowledged, entry.ID)
				} else {
					unknown = append(unknown, entry.ID)
				}
				continue
			}
			state, err := inboxCommit(tx, s.user.Id, session, entry, now)
			if err != nil {
				return err
			}
			id := entry.ID
			if entry.Kind == "request_update" {
				if r, err := itemFind(tx, entry.ID); err == nil {
					id = r.GetString("reply_to")
				}
			}
			intake = append(intake, map[string]any{"id": id, "kind": entry.Kind, "version": 1, "state": state})
			if state == "committed" {
				acknowledged = append(acknowledged, id)
			} else {
				unknown = append(unknown, id)
			}
		}
		return nil
	})
	if err != nil {
		s.app.Logger().Warn("omni inbox receipt write failed", "session_id", session, "error", err)
		return nil, omniFail("upstream_unavailable")
	}
	out := map[string]any{"acknowledged": acknowledged, "unknown": unknown, "status": "acknowledged"}
	if len(intake) > 0 {
		out["intake"] = intake
	}
	return out, nil
}

// inboxCommit marks one offered entry read: committed when this session holds
// the same generation (or already read it), fenced otherwise.
func inboxCommit(app core.App, person, session string, entry omniReceiptEntry, now time.Time) (string, error) {
	raw, _, _ := strings.Cut(strings.TrimPrefix(entry.Status, "i:"), ":")
	generation, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || generation < 1 {
		return "fenced", nil
	}
	rc, ok := receiptOf(app, entry.ID, person)
	if !ok || rc.Session != session || rc.Generation != generation {
		return "fenced", nil
	}
	if rc.Read != "" {
		return "committed", nil
	}
	if rc.LeaseUntil <= omniDate(time.Now()) {
		// The offer lapsed (another session may take it now): never commit it late.
		return "fenced", nil
	}
	if err := receiptRead(app, entry.ID, person, session, now); err != nil {
		return "", err
	}
	return "committed", nil
}

func omniToolAcknowledge(s omniScope, args map[string]any) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "session_id"))
	if f != nil {
		return nil, f
	}
	cursor, ok := args["cursor"].(string)
	if !ok {
		return nil, omniFail("invalid_request")
	}
	entries, f := omniDecodeReceipt(s, agent.GetString("session_id"), cursor)
	if f != nil {
		return nil, f
	}
	return omniAckReceipt(s, agent, entries)
}

// omniV8InboxProbe reports whether an item routed to the session arrived
// after `after` (read_inbox wait_s).
func omniV8InboxProbe(s omniScope, agent *core.Record, after string) func() bool {
	return func() bool {
		rows, err := inboxCandidates(s, agent, time.Now(), 1, after)
		if err == nil && len(rows) > 0 {
			return true
		}
		controls, err := omniControlCommands(s, agent.GetString("session_id"), time.Now(), 1)
		return err == nil && len(controls) > 0
	}
}

// omniHeldForProjects lists, for a person, up to five unread items addressed
// to them about a project in which none of their sessions is live: read
// returns them under waiting_for_project so a session can show a notice.
func omniHeldForProjects(app core.App, owner string, now time.Time) []map[string]any {
	if owner == "" {
		return nil
	}
	p := dbx.Params{"person_owner": owner}
	omniPersonPresenceParams(app, p, now)
	var rows []struct {
		Kind    string `db:"kind"`
		ID      string `db:"id"`
		Project string `db:"project"`
		Title   string `db:"title"`
		From    string `db:"from_name"`
	}
	err := app.DB().NewQuery(`SELECT CASE WHEN m.kind = 'ask' THEN 'request' ELSE 'message' END AS kind, m.id AS id, m.project AS project, m.title AS title,
  COALESCE(json_extract(m.data, '$.from_name'), '') AS from_name
 FROM receipts rc JOIN items m ON m.id = rc.item
 WHERE rc.person = {:person_owner} AND rc.read_at = '' AND m.place = '' AND ` + itemPersonAddressed("m") + `
  AND (m.kind = 'ask' AND m.state IN ('open','accepted') OR m.kind = 'message' AND m.reply_to = '' AND m.thread = '')
  AND m.project NOT IN ('', 'unscoped') AND m.created > {:person_hold_cutoff} AND ` + omniOwnerKnowsProjectSQL("m", "{:person_owner}") + `
  AND NOT EXISTS (SELECT 1 FROM mm_agents a WHERE a.owner = {:person_owner} AND ` + omniPersonLive + ` AND a.project = m.project)
 ORDER BY m.created DESC LIMIT 5`).Bind(p).All(&rows)
	if err != nil {
		app.Logger().Warn("omni held notices failed", "error", err)
		return nil
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		item := map[string]any{"kind": r.Kind, "id": r.ID, "project_id": r.Project, "company": Tenant(app)}
		if r.Title != "" {
			item["title"] = r.Title
		}
		if r.From != "" {
			item["author_name"] = r.From
		}
		out = append(out, item)
	}
	return out
}
