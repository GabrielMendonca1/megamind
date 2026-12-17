package megamind

import (
	"database/sql"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		for _, sql := range []string{
			`ALTER TABLE mm_person_inbox ADD COLUMN lease_until TEXT NOT NULL DEFAULT ''`,
			`CREATE TABLE mm_person_ttl (kind TEXT NOT NULL, item TEXT NOT NULL, seconds INTEGER NOT NULL, PRIMARY KEY (kind,item)) WITHOUT ROWID`,
		} {
			if _, err := app.DB().NewQuery(sql).Execute(); err != nil {
				return err
			}
		}
		return nil
	}, nil, "omni_person_inbox_v2.go")
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`CREATE TABLE IF NOT EXISTS mm_person_inbox (
    recipient TEXT NOT NULL, kind TEXT NOT NULL, item TEXT NOT NULL, session TEXT NOT NULL, offered INTEGER NOT NULL,
    PRIMARY KEY (recipient,kind,item)
  ) WITHOUT ROWID`).Execute()
		return err
	}, func(app core.App) error {
		_, err := app.DB().NewQuery(`DROP TABLE mm_person_inbox`).Execute()
		return err
	}, "omni_person_inbox.go")
}

// Person presence is independent of project, protocol and directory visibility.
const omniPersonLive = `a.closed = 0 AND a.last_seen >= {:person_since}
 AND a.harness NOT IN ('desktop','mcp') AND NOT (a.harness = 'pi' AND a.note = {:person_desktop_note})`

func omniPersonPresenceParams(p dbx.Params, now time.Time) {
	p["person_now"] = omniDate(now)
	p["person_hold_cutoff"] = omniDate(now.Add(-omniPersonMaxHold))
	p["person_active"] = omniDate(now.Add(-omniActiveWindow))
	p["person_since"] = omniDate(now.Add(-omniIdleWindow))
	p["person_desktop_note"] = omniChatDesktopNote
	p["person_future"] = omniDate(now.Add(5 * time.Minute))
}

// These are only called with server-owned column/table names. Resolve the typed
// thread root first; a legacy reply_to names a chat message or request directly.
func omniPersonOriginSQL(table, row, owner string) string {
	root := func(prefix, source, author, session, legacy string) string {
		ref := "substr(" + row + ".thread_id, 1, " + strconv.Itoa(len(prefix)+1) + ") = '" + prefix + ":' AND root.id = substr(" + row + ".thread_id, " + strconv.Itoa(len(prefix)+2) + ")"
		if legacy != "" {
			ref = "(" + ref + " OR (" + row + ".thread_id = '' AND " + row + ".reply_to = root.id))"
		}
		return "(SELECT " + session + " FROM " + source + " root WHERE root." + author + " = " + owner + " AND " + ref + ")"
	}
	chatLegacy, requestLegacy := "", ""
	if table == "mm_chat_messages" {
		chatLegacy = "reply_to"
	}
	if table == "mm_messages" {
		requestLegacy = "reply_to"
	}
	return "COALESCE(" + root("chat", "mm_chat_messages", "author", "COALESCE(NULLIF(root.private_session, ''), root.author_session)", chatLegacy) + ", " +
		root("direct", "mm_messages", "from_owner", "root.from_session", "") + ", " + root("request", "mm_requests", "from_owner", "root.from_session", requestLegacy) + ", '')"
}

// Only real user input counts (alignment §1/§4): a pin does not make a
// session that never had input win a person DM. Among sessions that may take
// the item, an explicit pin ("receive here", contract §8) still ranks first.
const omniPersonHasInput = `(a.last_input_at != '' AND a.last_input_at <= {:person_future})`

// omniPersonMayTake: a session with input always qualifies; a
// session without input yet qualifies only while none of the owner's other
// live sessions has input (alignment §4: a fresh session must not capture
// generic DMs while another of the person's sessions is active).
func omniPersonMayTake(owner string, scope ...string) string {
	other := strings.NewReplacer("a.", "b.").Replace(omniPersonLive + " AND " + omniPersonHasInput)
	if len(scope) > 0 && scope[0] != "" {
		// Within a project, only that project's sessions compete.
		other += " AND " + scope[0]
	}
	// A session without input must also be active now: a fresh session that
	// went quiet past the active window wakes nobody, as before.
	return "(" + omniPersonHasInput + " OR (a.last_seen >= {:person_active} AND NOT EXISTS (SELECT 1 FROM mm_agents b WHERE b.owner = " + owner + " AND " + other + ")))"
}

// omniPersonProjectScope keeps an item for a person in its project: an item
// of project X is only ever taken by the person's sessions in X, never by a
// session of another project (a pin only ranks sessions within the project).
// An item without a project belongs to the person's home: their sessions
// without a project. A personal (hidden) session takes only its owner's own
// items. With no session in the project the item waits (and the desktop is
// asked to open one there); read lists it under waiting_for_project so other
// sessions can show a notice without putting it in their model's context.
// Thread replies to an origin session are routed before this scope applies.
func omniPersonProjectScope(table, row, session, owner string) string {
	if !omniStrictAddressing() {
		return omniPersonProjectScopeLegacy(table, row, session, owner)
	}
	if table != "mm_messages" && table != "mm_requests" && table != "mm_chat_messages" {
		return ""
	}
	sender := row + ".from_owner"
	if table == "mm_chat_messages" {
		sender = row + ".author"
	}
	return "((CASE WHEN " + row + ".project IN ('', 'unscoped') THEN " + session + ".project IN ('', 'unscoped') ELSE " + session + ".project = " + row + ".project END)" +
		" AND (" + session + ".hidden = 0 OR " + sender + " = " + owner + "))"
}

// omniPersonProjectScopeLegacy is the scope without strict addressing: an
// item of a project the owner never worked in is treated as unscoped, and
// with inbox first a pinned session takes others' DMs of any project.
func omniPersonProjectScopeLegacy(table, row, session, owner string) string {
	if omniPersonInboxFirst() && (table == "mm_messages" || table == "mm_chat_messages") {
		sender := row + ".from_owner"
		if table == "mm_chat_messages" {
			sender = row + ".author"
		}
		return "(" + sender + " = " + owner + " OR " + session + ".inbox_pin OR (" + row + ".project NOT IN ('', 'unscoped') AND " + session + ".project = " + row + ".project))"
	}
	if table != "mm_messages" && table != "mm_requests" {
		return ""
	}
	return "(" + row + ".project IN ('', 'unscoped') OR " + session + ".project = " + row + ".project OR NOT " + omniOwnerKnowsProjectSQL(row, owner) + ")"
}

// omniPersonInboxFirst reads MEGAMIND_PERSON_INBOX_FIRST[_<TENANT>]=1.
func omniPersonInboxFirst() bool {
	v := os.Getenv("MEGAMIND_PERSON_INBOX_FIRST_" + strings.ToUpper(Tenant()))
	if v == "" {
		v = os.Getenv("MEGAMIND_PERSON_INBOX_FIRST")
	}
	return v == "1"
}

func omniOwnerKnowsProjectSQL(row, owner string) string {
	return "EXISTS (SELECT 1 FROM mm_agents k WHERE k.owner = " + owner + " AND (k.project = " + row + ".project OR (json_valid(k.desktop_projects) AND EXISTS (SELECT 1 FROM json_each(k.desktop_projects) j WHERE j.value = " + row + ".project))))"
}

func omniPersonWinnerSQL(table, row, kind, id, owner string) string {
	live := " FROM mm_agents a WHERE a.owner = " + owner + " AND " + omniPersonLive
	// A session never receives its own person-addressed item back (a child's
	// report to its closed origin goes to another of the owner's sessions).
	sender := "from_session"
	if table == "mm_chat_messages" {
		sender = "author_session"
	}
	live += " AND a.session_id != COALESCE(" + row + "." + sender + ", '')"
	protocol := `a.agent_protocol = 'v7' AND a.harness IN ('pi','claude-code','codex')`
	if kind == "task" {
		live += " AND " + protocol
	} else {
		// Stamped messages aren't runnable on the legacy fallback wire.
		live += " AND (NOT (" + omniStampedPartsSQL(row+".parts") + ") OR (" + protocol + "))"
	}
	assigned := `SELECT p.session FROM mm_person_inbox p WHERE p.recipient = ` + owner + ` AND p.kind = '` + kind + `' AND p.item = ` + id
	version := "1"
	if kind == "task" {
		version = row + ".revision"
	}
	lease := `SELECT l.session FROM mm_inbox_intake l WHERE l.recipient = ` + owner + ` AND l.kind = '` + kind + `' AND l.item = ` + id + ` AND l.version = ` + version + `
  AND l.state = 'reserved' AND l.expires_at > {:person_now} AND EXISTS (SELECT 1` + live + ` AND a.session_id = l.session AND a.device = l.device)`
	origin := omniPersonOriginSQL(table, row, owner)
	scope := omniPersonProjectScope(table, row, "a", owner)
	scoped := ""
	if scope != "" {
		scoped = " AND " + scope
	}
	others := omniPersonProjectScope(table, row, "b", owner)
	eligible := row + ".created > {:person_hold_cutoff}"
	if table == "mm_messages" {
		eligible += " AND " + omniUnthreadedDirectSQL(row)
	}
	return "CASE WHEN " + eligible + " THEN COALESCE((" + lease + "), (" + assigned +
		" AND p.offered = 1 AND p.lease_until > {:person_now} AND EXISTS (SELECT 1" + live + " AND a.session_id = p.session)), " +
		"(SELECT a.session_id" + live + " AND a.session_id = " + origin + "), (SELECT a.session_id" + live + scoped + " AND " + omniPersonMayTake(owner, others) + ` ORDER BY
  a.inbox_pin DESC, CASE WHEN a.inbox_pin THEN a.inbox_pinned_at ELSE '' END DESC,
  CASE WHEN a.last_input_at <= {:person_future} THEN a.last_input_at ELSE '' END DESC, a.last_seen DESC, a.id ASC LIMIT 1), (` +
		assigned + " AND p.offered = 0 AND EXISTS (SELECT 1" + live + scoped + " AND a.session_id = p.session AND " + omniPersonMayTake(owner, others) + "))) END"
}

func omniPersonOnline(app core.App, owner string, now time.Time) (bool, error) {
	p := dbx.Params{"person_owner": owner}
	omniPersonPresenceParams(p, now)
	var online bool
	err := app.DB().NewQuery("SELECT EXISTS (SELECT 1 FROM mm_agents a WHERE a.owner = {:person_owner} AND " + omniPersonLive + ")").Bind(p).Row(&online)
	return online, err
}

// The sender identity and content provenance are stored by trusted ingress.
func omniPersonWakeProjection(app core.App, item map[string]any, message *core.Record, owner, session string) error {
	sender := message.GetString("from_owner")
	if message.Collection().Name == "mm_chat_messages" {
		sender = message.GetString("author")
		if message.GetString("author_kind") == "human" {
			return nil
		}
	}
	if owner == "" || sender != owner {
		return nil
	}
	item["from_self"] = true
	if item["to_kind"] != "actor" {
		return nil
	}
	parts, _ := item["parts"].([]map[string]any)
	for _, part := range parts {
		switch part["provenance"] {
		case "direct_human", "human_prompt", omniOwnerOAuthProvenance:
			// The owner speaking, directly or through their granted client.
			return nil
		}
	}
	table := message.Collection().Name
	var origin string
	err := app.DB().NewQuery("SELECT " + omniPersonOriginSQL(table, "m", "{:owner}") + " FROM " + table + " m WHERE id = {:id}").Bind(dbx.Params{"id": message.Id, "owner": owner}).Row(&origin)
	if err == nil && origin != session {
		item["wake"] = false
	}
	return err
}

func omniFindPersonSession(app core.App, r *core.Record, owner, kind, item string, now time.Time) (*core.Record, error) {
	mode, err := omniRouting(app)
	if err != nil || mode == omniRoutingPaused {
		return nil, err
	}
	p := dbx.Params{"id": r.Id, "person_owner": owner, "person_item": item}
	omniPersonPresenceParams(p, now)
	table := r.Collection().Name
	var session string
	err = app.DB().NewQuery("SELECT COALESCE(" + omniPersonWinnerSQL(table, "m", kind, "{:person_item}", "{:person_owner}") + ", '') FROM " + table + " m WHERE m.id = {:id}").Bind(p).Row(&session)
	if err != nil || session == "" {
		return nil, err
	}
	a, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s} && owner = {:o}", dbx.Params{"s": session, "o": owner})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

func omniPersonRecordKind(r *core.Record) string {
	switch r.Collection().Name {
	case "mm_messages":
		return "message"
	case "mm_requests":
		if r.GetString("board_state") != "" {
			return "task"
		}
		return "request"
	}
	return "chat"
}

// A hello that ends an offline interval gets first refusal of the backlog.
// This is not an offer: if that session disappears before reading, a later
// session can still take the item. Once offered, only that session can retry.
func omniSavePersonPresence(app core.App, agent *core.Record, now time.Time) error {
	if omniChatIsDesktop(agent) || agent.GetString("harness") == "mcp" {
		return app.Save(agent)
	}
	return app.RunInTransaction(func(tx core.App) error {
		p := dbx.Params{"person_owner": agent.GetString("owner"), "session": agent.GetString("session_id"), "channel": omniChatChannel()}
		omniPersonPresenceParams(p, now)
		p["tasks"] = agent.GetString("agent_protocol") == "v7" && omniV7Harness(agent.GetString("harness"))
		// Use the pre-hello presence snapshot, even for a resurrected session.
		online, err := omniPersonOnline(tx, agent.GetString("owner"), now)
		if err != nil {
			return err
		}
		if err := tx.Save(agent); err != nil {
			return err
		}
		// Held items go to the first session of an offline person, even one
		// without input yet; the winner query re-checks while others are live.
		if online {
			return nil
		}
		for _, query := range []string{
			`SELECT {:person_owner}, 'message', id, {:session}, 0 FROM mm_messages WHERE to_kind = 'actor' AND to_value = {:person_owner} AND acked_at = '' AND ` + omniUnthreadedDirectSQL("mm_messages"),
			`SELECT {:person_owner}, CASE WHEN board_state = '' THEN 'request' ELSE 'task' END, id, {:session}, 0 FROM mm_requests WHERE to_kind = 'actor' AND to_value = {:person_owner} AND acked_at = '' AND ((board_state = '' AND status IN ('sent','accepted')) OR (board_state = 'open' AND {:tasks}))`,
			`SELECT {:person_owner}, 'chat', w.id, {:session}, 0 FROM mm_chat_wakes w JOIN mm_chat_messages m ON m.id = w.message WHERE w.recipient = {:person_owner} AND w.acked_at = '' AND m.channel != {:channel}`,
		} {
			if _, err := tx.DB().NewQuery(`INSERT INTO mm_person_inbox (recipient,kind,item,session,offered) ` + query +
				` ON CONFLICT(recipient,kind,item) DO UPDATE SET session = excluded.session WHERE offered = 0`).Bind(p).Execute(); err != nil {
				return err
			}
		}
		return nil
	})
}

// Bind only after a read really offers the item (not for a board preview or
// an intake skipped by membership/lease validation). Both read paths hold the
// SQLite write transaction from election through binding.
func omniPersonOffer(app core.App, owner, kind, id, session string, now time.Time) error {
	p := dbx.Params{"owner": owner, "kind": kind, "id": id, "session": session}
	p["lease"] = omniDate(now.Add(omniIntakeLease))
	if _, err := app.DB().NewQuery(`INSERT INTO mm_person_inbox (recipient,kind,item,session,offered,lease_until) VALUES ({:owner},{:kind},{:id},{:session},1,{:lease})
 ON CONFLICT(recipient,kind,item) DO UPDATE SET session = excluded.session, offered = 1, lease_until = excluded.lease_until`).Bind(p).Execute(); err != nil {
		return err
	}
	return nil
}

// Legacy client receipts have no generation. When an offer exists, accept
// only the last offered session while its lease is valid. Direct and v7
// receipts keep their existing wire and validation respectively.
func omniLegacyPersonReceiptAllowed(app core.App, kind, id, owner, session string, now time.Time) bool {
	var allowed bool
	err := app.DB().NewQuery(`SELECT NOT EXISTS (SELECT 1 FROM mm_person_inbox
  WHERE recipient = {:owner} AND kind = {:kind} AND item = {:id} AND offered = 1
  AND (session != {:session} OR (lease_until != '' AND lease_until <= {:now})))`).Bind(dbx.Params{
		"owner": owner, "kind": kind, "id": id, "session": session, "now": omniDate(now),
	}).Row(&allowed)
	return err == nil && allowed
}

func omniRenewPersonDeadline(app core.App, kind, id string, now time.Time, item map[string]any) error {
	p := dbx.Params{"id": id, "now": omniDate(now)}
	table, key, ttl := "", "{:id}", omniMessageTTL
	switch kind {
	case "message":
		table = "mm_messages"
	case "chat":
		table, key, ttl = "mm_chat_messages", "(SELECT message FROM mm_chat_wakes WHERE id = {:id})", omniChatTTL
	case "request":
		table, ttl = "mm_requests", omniRequestTTL
	default:
		return nil
	}
	p["kind"], p["default"] = kind, int64(ttl.Seconds())
	// Pre-migration requests use their stored window if still plausible.
	if kind == "request" {
		if _, err := app.DB().NewQuery(`INSERT INTO mm_person_ttl (kind,item,seconds)
  SELECT 'request',id,CASE WHEN expires_at > created AND julianday(expires_at)-julianday(created) <= 7.001
   THEN CAST(ROUND((julianday(expires_at)-julianday(created))*86400) AS INTEGER) ELSE {:default} END
  FROM mm_requests WHERE id = {:id} ON CONFLICT DO NOTHING`).Bind(p).Execute(); err != nil {
			return err
		}
	}
	var at string
	err := app.DB().NewQuery(`UPDATE ` + table + ` SET expires_at = strftime('%Y-%m-%d %H:%M:%fZ', {:now},
  '+' || COALESCE((SELECT seconds FROM mm_person_ttl WHERE kind = {:kind} AND item = ` + table + `.id),{:default}) || ' seconds')
  WHERE id = ` + key + ` AND expires_at <= {:now} RETURNING expires_at`).Bind(p).Row(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, ok := item["expires_at"]; ok {
		if parsed, err := time.Parse("2006-01-02 15:04:05.000Z", at); err == nil {
			item["expires_at"] = omniStamp(parsed)
		}
	}
	return nil
}

func omniPrunePersonOffers(app core.App) {
	_, err := app.DB().NewQuery(`DELETE FROM mm_person_inbox AS p WHERE
  (kind = 'message' AND NOT EXISTS (SELECT 1 FROM mm_messages WHERE id = p.item)) OR
  (kind = 'chat' AND NOT EXISTS (SELECT 1 FROM mm_chat_wakes WHERE id = p.item)) OR
  (kind = 'request' AND NOT EXISTS (SELECT 1 FROM mm_requests WHERE id = p.item AND ` + omniPersonPendingRequestSQL + `)) OR
  (kind = 'task' AND NOT EXISTS (SELECT 1 FROM mm_requests WHERE id = p.item AND board_state = 'open' AND acked_at = ''))`).Execute()
	if err != nil {
		app.Logger().Warn("omni person inbox cleanup failed", "error", err)
	}
	_, _ = app.DB().NewQuery(`DELETE FROM mm_person_ttl AS p WHERE NOT EXISTS (SELECT 1 FROM mm_requests WHERE id = p.item AND ` + omniPersonPendingRequestSQL + `)`).Execute()
}

func omniIsPersonOffer(item map[string]any) bool {
	if item["to_kind"] != "actor" {
		return false
	}
	switch item["kind"] {
	case "message", "request", "task":
		return true
	case "chat":
		return item["channel"] != omniChatChannel() && item["explicit"] == true
	}
	return false
}

const omniPersonPendingRequestSQL = `to_kind = 'actor' AND acked_at = '' AND status IN ('sent','accepted')`

func omniPendingPersonRequest(r *core.Record) bool {
	status := r.GetString("status")
	return r.GetString("to_kind") == "actor" && r.GetDateTime("acked_at").IsZero() && (status == "sent" || status == "accepted")
}

func omniPersonDelivery(agent *core.Record, now time.Time) map[string]any {
	if agent == nil || agent.GetBool("closed") || agent.GetDateTime("last_seen").Time().Before(now.Add(-omniIdleWindow)) {
		return map[string]any{"state": "held"}
	}
	state := "queued"
	if agent.GetBool("idle") {
		state = "live"
	}
	delivery := map[string]any{"state": state}
	if !agent.GetBool("hidden") {
		delivery["session_id"], delivery["session_label"] = agent.GetString("session_id"), agent.GetString("label")
	}
	return delivery
}

const omniPersonMaxHold = 14 * 24 * time.Hour

func omniVisibleRequestSession(app core.App, session, viewer string) string {
	if session == "" {
		return ""
	}
	r, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session})
	if err != nil && !errors.Is(err, sql.ErrNoRows) || err == nil && r.GetBool("hidden") && r.GetString("owner") != viewer {
		return ""
	}
	return session
}

const (
	omniPersonItemCap = 100
	omniPersonByteCap = 64 << 20
)

func omniPersonHoldElapsed(r *core.Record, now time.Time) bool {
	return r.GetString("to_kind") == "actor" && r.GetDateTime("acked_at").IsZero() && !r.GetDateTime("created").Time().After(now.Add(-omniPersonMaxHold))
}

// Call under the same write transaction as the insertion. Check every pending
// actor inbox source, using byte lengths and server-measured attachment sizes.
func omniAdmitPersonItem(app core.App, owner string, item *core.Record) *omniFailure {
	if owner == "" || owner == "unassigned" {
		return nil
	}
	sizeSQL := func(alias string) string {
		return `length(CAST(` + alias + `.body AS BLOB)) + COALESCE(length(CAST(` + alias + `.parts AS BLOB)),0) + COALESCE((SELECT sum(CAST(json_extract(value,'$.size') AS INTEGER)) FROM json_each(` + alias + `.attachments_meta)),0)`
	}
	direct, req, chat := sizeSQL("m"), sizeSQL("r")+` + length(CAST(r.title AS BLOB))`, sizeSQL("m")
	var totals struct {
		Count int   `db:"count"`
		Bytes int64 `db:"bytes"`
	}
	err := app.DB().NewQuery(`SELECT count(*) AS count, COALESCE(sum(size),0) AS bytes FROM (
 SELECT ` + direct + ` AS size FROM mm_messages m WHERE m.to_kind = 'actor' AND m.to_value = {:owner} AND m.acked_at = ''
 UNION ALL SELECT ` + req + ` FROM mm_requests r WHERE r.to_kind = 'actor' AND r.to_value = {:owner} AND r.acked_at = '' AND (r.board_state = 'open' OR (r.board_state = '' AND r.status IN ('sent','accepted')))
 UNION ALL SELECT ` + chat + ` FROM mm_chat_wakes w JOIN mm_chat_messages m ON m.id = w.message WHERE w.recipient = {:owner} AND w.acked_at = '' AND m.channel != {:channel}
 )`).Bind(dbx.Params{"owner": owner, "channel": omniChatChannel()}).One(&totals)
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
