package megamind

import (
	"cmp"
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
}

// omniReceiptCursorMax is the longest cursor omniEncodeReceipt can emit.
var omniReceiptCursorMax = func() int {
	entries := make([]omniReceiptEntry, omniAckBatch)
	for i := range entries {
		entries[i] = omniReceiptEntry{ID: strings.Repeat("x", 15), Kind: "request_update", Status: "i:9223372036854775807:2147483647"}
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

// inboxCandidates selects the items routed to agent among its person's
// unread receipts. Pages fetch the records here; wait probes need just one ID.
func inboxCandidates(s omniScope, agent *core.Record, now time.Time, after string) (*dbx.SelectQuery, error) {
	p := dbx.Params{}
	session := agent.GetString("session_id")
	p["owner"], p["session"], p["device"], p["now"], p["channel"] = agent.GetString("owner"), session, s.device.Id, omniDate(now), Tenant(s.app)
	p["project"] = agent.GetString("project")
	omniPersonPresenceParams(s.app, p, now)
	// A post's copy for the owner's own personal session that opened its thread.
	routes := []string{"m.to_session = {:session}", "(rc.person = m.from_person AND json_extract(m.data, '$.copy_session') = {:session})"}
	if !agent.GetBool("hidden") && !omniChatIsDesktop(agent) {
		// Device-addressed sends never land in a personal pane.
		branch, err := omniDeviceIntakeBranch(s, agent, now)
		if err != nil {
			return nil, err
		}
		routes = append(routes, "(m.to_session = '' AND m.to_device = {:device} AND "+branch+")")
	}
	if !omniChatIsDesktop(agent) {
		routes = append(routes, "(m.to_session = '' AND m.to_device = '' AND "+itemWinnerSQL("m", "rc.person")+" = {:session})")
	}
	filter := `rc.person = {:owner} AND rc.read_at = '' AND (m.kind = 'message' OR (m.kind = 'ask' AND m.state IN ('open','accepted')))
 AND (m.expires_at > {:now} OR (m.to_session = '' AND m.to_device = '') OR json_extract(m.data, '$.update') IS NOT NULL)
 AND (m.from_person = '' OR m.from_person IN (SELECT id FROM users WHERE role IN ('user','admin','readonly')))
 AND (m.place = '' OR m.place = {:channel} OR m.to_person = {:owner} OR m.from_person = {:owner})
 AND (` + strings.Join(routes, " OR ") + ")"
	// Asked again now that it would be handed over: the person may have turned the
	// hive off for their sessions, or somebody stopped it.
	filter += ` AND (json_extract(m.data, '$.hive') IS NULL OR m.from_person = '' AND EXISTS (SELECT 1 FROM teams WHERE kind = 'hive' AND enabled = 1)
  AND NOT EXISTS (SELECT 1 FROM person_prefs q WHERE q.person = {:owner} AND q.hive_quiet = 1))`
	if !(agent.GetString("agent_protocol") == "v7" && omniAgentHarness(agent.GetString("harness"))) {
		// A stamped instruction is only runnable on the v7 wire.
		filter += " AND NOT (" + omniStampedPartsSQL("m.parts") + ")"
	}
	if after != "" {
		filter += " AND m.created > {:after}"
		p["after"] = after
	}
	return s.app.RecordQuery(omniItems).From("receipts rc").
		InnerJoin("items m", dbx.NewExp("m.id = rc.item")).
		Where(dbx.NewExp(filter, p)), nil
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

// inboxPage builds a session's page: the items, leased to it, and their
// receipt entries.
func inboxPage(s omniScope, agent *core.Record, limit int) ([]map[string]any, []omniReceiptEntry, error) {
	now := time.Now()
	query, err := inboxCandidates(s, agent, now, "")
	if err != nil {
		return nil, nil, err
	}
	var rows []*core.Record
	if err := query.Select("m.*").OrderBy("m.created", "m.id").Limit(int64(limit)).All(&rows); err != nil {
		return nil, nil, err
	}
	owner := agent.GetString("owner")
	session := agent.GetString("session_id")
	items := []map[string]any{}
	receipt := []omniReceiptEntry{}
	handles := pageHandles(s.app)
	for _, r := range rows {
		item, kind := inboxRender(s.app, r, agent, handles)
		if item == nil {
			continue
		}
		generation, err := inboxLease(s.app, r.Id, owner, session, now)
		if err != nil {
			return nil, nil, err
		}
		if kindIsPerson(r) && r.GetString("kind") == itemAsk {
			if err := omniRenewPersonDeadline(s.app, r, now, item); err != nil {
				return nil, nil, err
			}
		}
		item["version"], item["generation"] = 1, generation
		items = append(items, item)
		receipt = append(receipt, omniReceiptEntry{ID: r.Id, Kind: kind, Status: "i:" + strconv.FormatInt(generation, 10) + ":1"})
	}
	if len(items) == limit {
		return items, receipt, nil
	}
	controls, err := omniControlCommands(s, session, now, limit-len(items))
	if err != nil {
		return nil, nil, err
	}
	for _, r := range controls {
		// The session's owner queues a control, or another owner of the company
		// a transcript: through a granted OAuth client (oauth) or a device
		// credential (device).
		via := "oauth"
		if r.GetString("oauth_client_id") == "" {
			via = "device"
		}
		item := map[string]any{"kind": "control", "action": r.GetString("kind"), "id": r.Id, "command_id": r.Id, "from_via": via, "from_owner_id": r.GetString("actor")}
		omniWithSelf(item, r.GetString("actor"), owner)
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
func inboxRender(app core.App, r, agent *core.Record, handle func(string) string) (map[string]any, string) {
	session := agent.GetString("session_id")
	owner := agent.GetString("owner")
	kind, value := itemAddress(r)
	routed := "direct"
	threaded := r.GetString("kind") == itemMessage && r.GetString("place") == "" && (r.GetString("reply_to") != "" || r.GetString("thread") != "")
	if kind == "actor" && !threaded || r.GetString("place") != "" && kind != "session" {
		routed = "elected"
	}
	var item map[string]any
	data := itemData(r)
	projected, projectionData := r, data
	receiptKind := "message"
	switch {
	case omniArgString(data, "update") != "":
		ask, err := itemFindKind(app, r.GetString("reply_to"), itemAsk)
		if err != nil {
			return nil, ""
		}
		projected, projectionData = ask, itemData(ask)
		item = inboxAnswer(app, ask, r, owner, projectionData)
		receiptKind = "request_update"
		kind, value, routed = "session", session, "direct"
	case r.GetString("place") != "":
		item = omniChatFields(r, data)
		item["kind"] = "message"
		item["reply_ref"], item["explicit"] = "chat:"+r.Id, true
		receiptKind = "chat"
	default:
		from := r.GetString("from_session")
		item = inboxDirect(app, r, owner, handle(from), data)
		if r.GetString("kind") == itemAsk {
			receiptKind = "request"
		}
	}
	if kind == "" {
		kind, value = "actor", owner
	}
	item["to_kind"], item["project"], item["routed"] = kind, r.GetString("project"), routed
	item["to"] = omniAddress(kind, value)
	if steer := omniArgString(data, "steer_mode"); steer != "" {
		item["steer"] = map[string]any{"mode": steer}
	}
	// The typed projection a v7 runtime reads; an answer projects its ask.
	files, _ := item["attachments"].([]map[string]any)
	message := itemProjection(projected, projectionData, files)
	item["message"], item["parts"] = message, message["parts"]
	if repo := message["repo"]; repo != nil {
		item["repo"] = repo
	}
	if omniSameOwner(r.GetString("from_person"), owner) && receiptKind != "request_update" {
		item["from_self"] = true
		if (receiptKind == "message" || receiptKind == "chat") && kind == "actor" && !itemOwnerSpoke(message) {
			// The owner's own item from another session wakes only the thread's origin.
			if origin := itemOrigin(app, r, owner); origin != session {
				item["wake"] = false
			}
		}
	}
	omniWithLabelFields(app, item, r, owner)
	return item, receiptKind
}

// itemOwnerSpoke: the owner's own words, typed in the App or sent through
// their granted client, reach their sessions as their own input.
func itemOwnerSpoke(message map[string]any) bool {
	parts, _ := message["parts"].([]map[string]any)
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
	err := app.DB().NewQuery("SELECT " + itemOriginSQL("m", "{:owner}") + " FROM items m WHERE m.id = {:id}").Bind(dbx.Params{"id": r.Id, "owner": owner}).Row(&origin)
	logLookup(app, "item origin", err)
	return origin
}

func itemAskOf(app core.App, answer *core.Record) *core.Record {
	ask, err := itemFindKind(app, answer.GetString("reply_to"), itemAsk)
	if err != nil {
		return answer
	}
	return ask
}

func inboxDirect(app core.App, r *core.Record, owner, handle string, data map[string]any) map[string]any {
	from, label := r.GetString("from_session"), omniArgString(data, "from_label")
	item := omniWithSender(map[string]any{"id": r.Id, "kind": r.GetString("kind"),
		"body": r.GetString("body"), "created_at": omniStamp(r.GetDateTime("created").Time())},
		r.GetString("from_person"), r.GetString("via"))
	if r.GetString("kind") == itemAsk {
		item["from"] = omniFrom("agent", handle, label, omniVisibleRequestSession(app, from, owner))
		item["reply_ref"] = "request:" + r.Id
		item["ask"] = map[string]any{"title": r.GetString("title"), "status": askWireState(r.GetString("state"))}
		item["expires_at"] = omniStamp(r.GetDateTime("expires_at").Time())
		if kindIsPerson(r) {
			item["explicit"] = true
		}
		if by := omniVisibleRequestSession(app, omniArgString(data, "inbox_handled_by_session"), owner); by != "" {
			item["handled_by_session"] = by
		}
	} else {
		if omniArgString(data, "private_session") != "" {
			from = ""
		}
		item["from"] = omniFrom(cmp.Or(omniArgString(data, "author_kind"), "agent"), handle, label, from, r.GetString("project"))
		item["reply_ref"] = "direct:" + r.Id
	}
	return omniDirectAttachmentItems(item, r)
}

// inboxAnswer is the reply to an ask the session sent: labelled with whoever
// answered, never with the asker.
func inboxAnswer(app core.App, ask, answer *core.Record, owner string, data map[string]any) map[string]any {
	updater := omniRequestUpdateOwner(ask)
	assignee := ask.GetString("assignee")
	var from map[string]any
	if omniSameOwner(updater, owner) {
		from = omniOwnedSessionFrom(app, assignee, owner)
	}
	if from == nil {
		handler := omniVisibleRequestSession(app, assignee, owner)
		name := omniArgString(data, "handled_by_name")
		if handler != "" || name == "" {
			from = omniFrom("agent", omniHandleOfSession(app, handler), "", handler)
		} else {
			handle := omniOwnerHandle(app, omniArgString(data, "handled_by"))
			// Only a confirmed device reply is an agent; anything else keeps the
			// human attribution.
			kind := "human"
			if omniArgString(data, "reply_via") == "device" {
				kind = "agent"
			}
			from = omniFrom(kind, handle, name, "")
		}
	}
	item := map[string]any{"id": ask.Id, "kind": "reply", "from": from, "body": itemResult(ask),
		"created_at": omniStamp(answer.GetDateTime("created").Time()),
		"ask":        map[string]any{"title": ask.GetString("title"), "status": askWireState(ask.GetString("state"))},
		"reply_ref":  "request:" + ask.Id, "expires_at": omniStamp(ask.GetDateTime("expires_at").Time())}
	omniWithSelf(item, updater, owner)
	omniWithSender(item, updater, omniArgString(data, "reply_from_via"))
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
	data := itemData(r)
	return cmp.Or(omniArgString(data, "reply_from_owner_id"), omniArgString(data, "handled_by"))
}

// omniReadPage leases the next page of a session's inbox to it. The entries
// are what the page's cursor commits.
func omniReadPage(s omniScope, agent *core.Record, limit int) (map[string]any, []omniReceiptEntry, *omniFailure) {
	var items []map[string]any
	var receipt []omniReceiptEntry
	err := s.app.RunInTransaction(func(tx core.App) error {
		scoped := s
		scoped.app = tx
		current, err := tx.FindRecordById("mm_agents", agent.Id)
		if err != nil {
			return err
		}
		items, receipt, err = inboxPage(scoped, current, limit)
		return err
	})
	if err != nil {
		return nil, nil, omniFail("upstream_unavailable")
	}
	out := map[string]any{"items": items, "cursor": omniEncodeReceipt(s, agent.GetString("session_id"), receipt)}
	if !omniChatIsDesktop(agent) && !isTeamSession(agent) {
		if held := omniHeldForProjects(s.app, agent.GetString("owner"), time.Now()); len(held) > 0 {
			out["waiting_for_project"] = held
		}
	}
	return out, receipt, nil
}

// omniAckReceipt commits the entries of a page: each item is read when this
// session still holds the lease it was offered under.
func omniAckReceipt(s omniScope, agent *core.Record, entries []omniReceiptEntry) (map[string]any, *omniFailure) {
	session := agent.GetString("session_id")
	acknowledged, unknown := []string{}, []string{}
	intake := []map[string]any{}
	err := s.app.RunInTransaction(func(tx core.App) error {
		now := time.Now()
		scoped := s
		scoped.app = tx
		for _, entry := range entries {
			id := entry.ID
			var committed bool
			if entry.Kind == "control" {
				var err error
				committed, err = omniControlAck(scoped, id, session, now)
				if err != nil {
					return err
				}
			} else {
				state, err := inboxCommit(tx, s.user.Id, session, entry, now)
				if err != nil {
					return err
				}
				committed = state == "committed"
				if entry.Kind == "request_update" {
					if r, err := itemFind(tx, id); err == nil {
						id = r.GetString("reply_to")
					}
				}
				intake = append(intake, map[string]any{"id": id, "kind": entry.Kind, "version": 1, "state": state})
			}
			if committed {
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

// omniAcknowledge commits the page a cursor came with.
func omniAcknowledge(s omniScope, agent *core.Record, cursor string) (map[string]any, *omniFailure) {
	entries, f := omniDecodeReceipt(s, agent.GetString("session_id"), cursor)
	if f != nil {
		return nil, f
	}
	return omniAckReceipt(s, agent, entries)
}

// omniInboxProbe reports whether an item routed to the session arrived
// after `after` (read_inbox wait_s).
func omniInboxProbe(s omniScope, agent *core.Record, after string) func() bool {
	return func() bool {
		q, err := inboxCandidates(s, agent, time.Now(), after)
		var id string
		if err == nil && q.Select("m.id").Limit(1).Row(&id) == nil {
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
 ORDER BY m.created DESC, m.id DESC LIMIT 5`).Bind(p).All(&rows)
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
