package migrations

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// 0002_items converts a hub database of the old schema (main eb6e873: the 79
// migrations before the baseline) into the items model, in the migration's
// transaction, at hub start:
//
//   - mm_requests (asks), mm_messages, mm_chat_messages (posts in a place),
//     mm_handoffs, mm_board (notes), mm_claims become items, keeping their ids
//     and their files;
//   - who still has to read what (acked_at, chat wakes, person offers, intake
//     leases) becomes receipts; an answer its asker has not seen becomes an
//     answer item for the asking session;
//   - mm_event_log becomes events, keeping the sequence numbers the broker's
//     cursors point at;
//   - the old tables and the dead Beszel tables are dropped.
//
// It logs one row-count report. A database without the old tables (a fresh
// one, or one already converted) is left alone, so it is idempotent.
func init() {
	m.Register(convertToItems, nil, "0002_items.go")
}

// lastOldMigration is the last migration of the old schema; a database that
// did not run it is not at main eb6e873 and must upgrade through it first.
const lastOldMigration = "zzzzzzzzzzzzzzzzzzzzzzzzz_space_detach.go"

// ItemsReport is the row counts of one conversion (also logged).
type ItemsReport map[string]int

// LastItemsReport is the report of the last conversion in this process.
var LastItemsReport ItemsReport

func tableExists(app core.App, name string) bool {
	var n int
	_ = app.DB().NewQuery("SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = {:n}").Bind(dbx.Params{"n": name}).Row(&n)
	return n > 0
}

type oldRow = dbx.NullStringMap

func str(r oldRow, k string) string {
	if v, ok := r[k]; ok && v.Valid {
		return v.String
	}
	return ""
}

func oldRows(app core.App, query string, params dbx.Params) ([]oldRow, error) {
	rows := []oldRow{}
	q := app.DB().NewQuery(query)
	if params != nil {
		q.Bind(params)
	}
	err := q.All(&rows)
	return rows, err
}

func typedRef(ref string) string {
	for _, prefix := range []string{"chat:", "direct:", "request:"} {
		if strings.HasPrefix(ref, prefix) {
			return strings.TrimPrefix(ref, prefix)
		}
	}
	return ref
}

func convertToItems(app core.App) error {
	if !tableExists(app, "mm_requests") {
		return nil
	}
	var applied int
	if err := app.DB().NewQuery("SELECT count(*) FROM _migrations WHERE file = {:f}").Bind(dbx.Params{"f": lastOldMigration}).Row(&applied); err != nil {
		return err
	}
	if applied == 0 {
		return fmt.Errorf("items conversion: this database is older than main eb6e873 (%s not applied); upgrade it with that release first", lastOldMigration)
	}
	if err := CreateItems(app); err != nil {
		return err
	}
	// Group-channel posts of private rooms go to their room first.
	if err := repairPrivateRoomChannels(app); err != nil {
		return fmt.Errorf("items conversion: private room repair: %w", err)
	}
	c := &converter{app: app, report: ItemsReport{}, ids: map[string]string{}, clients: map[string]bool{}, now: time.Now()}
	// Approvals have no successor (the old hub approved every one by itself); say how many go.
	if tableExists(app, "mm_approvals") {
		var approvals int
		if err := app.DB().NewQuery("SELECT count(*) FROM mm_approvals").Row(&approvals); err != nil {
			return fmt.Errorf("items conversion: %w", err)
		}
		c.report["mm_approvals_dropped"] = approvals
	}
	for _, step := range []func() error{c.requests, c.messages, c.chat, c.handoffs, c.board, c.claims, c.events} {
		if err := step(); err != nil {
			return fmt.Errorf("items conversion: %w", err)
		}
	}
	if err := c.dropOld(); err != nil {
		return fmt.Errorf("items conversion: %w", err)
	}
	var items, receipts, events int
	_ = app.DB().NewQuery("SELECT count(*) FROM items").Row(&items)
	_ = app.DB().NewQuery("SELECT count(*) FROM receipts").Row(&receipts)
	_ = app.DB().NewQuery("SELECT count(*) FROM events").Row(&events)
	c.report["items"], c.report["receipts"], c.report["events"] = items, receipts, events
	LastItemsReport = c.report
	args := []any{}
	for _, k := range []string{"mm_requests", "mm_requests.tasks_skipped", "mm_messages", "mm_chat_messages", "mm_chat_wakes", "mm_handoffs", "mm_board", "mm_claims",
		"mm_event_log", "mm_approvals_dropped", "answers_unread", "files", "files_missing", "client_ids_dropped", "items", "receipts", "events"} {
		args = append(args, k, c.report[k])
	}
	app.Logger().Info("megamind items conversion", args...)
	// The hub's logs persist warnings only; the report also goes to stderr.
	parts := []string{}
	for i := 0; i+1 < len(args); i += 2 {
		parts = append(parts, fmt.Sprintf("%v=%v", args[i], args[i+1]))
	}
	log.Printf("megamind items conversion: %s", strings.Join(parts, " "))
	return nil
}

type converter struct {
	app     core.App
	report  ItemsReport
	ids     map[string]string // item id -> old table (collisions abort)
	clients map[string]bool   // from_person + client_id already taken
	items   *core.Collection
	now     time.Time
}

// item is one row of items, by column.
type item map[string]any

func (c *converter) insert(table string, it item) error {
	id := it["id"].(string)
	if prev, ok := c.ids[id]; ok {
		return fmt.Errorf("id %s is in %s and %s", id, prev, table)
	}
	c.ids[id] = table
	if client, _ := it["client_id"].(string); client != "" {
		key := fmt.Sprint(it["from_person"]) + "\x00" + client
		if c.clients[key] {
			it["client_id"] = ""
			c.report["client_ids_dropped"]++
		}
		c.clients[key] = true
	}
	for _, k := range []string{"place", "project", "thread", "reply_to", "from_person", "from_session", "from_device", "via", "to_person", "to_session",
		"to_device", "title", "body", "state", "result", "assignee", "expires_at", "updated", "client_id", "created"} {
		if _, ok := it[k]; !ok {
			it[k] = ""
		}
	}
	for _, k := range []string{"parts", "refs", "attachments_meta"} {
		if v, _ := it[k].(string); v == "" {
			it[k] = nil
		}
	}
	if v, _ := it["attachments"].(string); v == "" {
		it["attachments"] = "[]"
	}
	data := map[string]any{}
	if d, ok := it["data"].(map[string]any); ok {
		for k, v := range d {
			if v != nil && v != "" && v != false {
				data[k] = v
			}
		}
	}
	raw, _ := json.Marshal(data)
	it["data"] = string(raw)
	if _, err := c.app.DB().Insert("items", dbx.Params(it)).Execute(); err != nil {
		return fmt.Errorf("insert %s %s: %w", table, id, err)
	}
	return c.copyFiles(table, id, it["attachments"].(string))
}

// copyFiles copies an old record's files to its item (same id).
func (c *converter) copyFiles(table, id, attachments string) error {
	var names []string
	if json.Unmarshal([]byte(attachments), &names) != nil || len(names) == 0 {
		return nil
	}
	if c.items == nil {
		col, err := c.app.FindCollectionByNameOrId("items")
		if err != nil {
			return err
		}
		c.items = col
	}
	old, err := c.app.FindCollectionByNameOrId(table)
	if err != nil {
		return err
	}
	fsys, err := c.app.NewFilesystem()
	if err != nil {
		return err
	}
	defer fsys.Close()
	for _, name := range names {
		src := old.Id + "/" + id + "/" + name
		if ok, err := fsys.Exists(src); err != nil || !ok {
			c.report["files_missing"]++
			continue
		}
		if err := fsys.Copy(src, c.items.Id+"/"+id+"/"+name); err != nil {
			return fmt.Errorf("copy file %s: %w", src, err)
		}
		c.report["files"]++
	}
	return nil
}

func (c *converter) receipt(item, person, session, delivered, read, lease string, generation int64) error {
	if person == "" {
		return nil
	}
	_, err := c.app.DB().NewQuery(`INSERT INTO receipts (item, person, session, delivered_at, read_at, lease_until, generation)
 VALUES ({:i}, {:p}, {:s}, {:d}, {:r}, {:l}, {:g}) ON CONFLICT (item, person) DO UPDATE SET
  session = CASE WHEN excluded.session != '' THEN excluded.session ELSE receipts.session END,
  delivered_at = CASE WHEN receipts.delivered_at = '' THEN excluded.delivered_at ELSE receipts.delivered_at END,
  read_at = CASE WHEN receipts.read_at = '' OR excluded.read_at = '' THEN excluded.read_at ELSE receipts.read_at END`).
		Bind(dbx.Params{"i": item, "p": person, "s": session, "d": delivered, "r": read, "l": lease, "g": generation}).Execute()
	return err
}

// owner is the person of an old address.
func (c *converter) owner(kind, value string) string {
	var out string
	switch kind {
	case "actor":
		return value
	case "session":
		_ = c.app.DB().NewQuery("SELECT owner FROM mm_agents WHERE session_id = {:v}").Bind(dbx.Params{"v": value}).Row(&out)
	case "device":
		_ = c.app.DB().NewQuery("SELECT owner FROM mm_devices WHERE id = {:v}").Bind(dbx.Params{"v": value}).Row(&out)
	}
	return out
}

func address(it item, kind, value, owner string) {
	it["to_person"] = owner
	switch kind {
	case "session":
		it["to_session"] = value
	case "device":
		it["to_device"] = value
	case "actor":
		it["to_person"] = value
	}
}

// lease is the live offer of a person's item (the intake reservation or the
// legacy offer) and its generation.
func (c *converter) lease(owner, kind, id string) (session, until string, generation int64) {
	var intake struct {
		Session    string `db:"session"`
		Expires    string `db:"expires_at"`
		Generation int64  `db:"generation"`
		State      string `db:"state"`
	}
	if tableExists(c.app, "mm_inbox_intake") && c.app.DB().NewQuery(`SELECT session, expires_at, generation, state FROM mm_inbox_intake
 WHERE recipient = {:o} AND kind = {:k} AND item = {:i} ORDER BY version DESC LIMIT 1`).Bind(dbx.Params{"o": owner, "k": kind, "i": id}).One(&intake) == nil && intake.State == "reserved" {
		return intake.Session, intake.Expires, intake.Generation
	}
	var offer struct {
		Session string `db:"session"`
		Offered int    `db:"offered"`
		Lease   string `db:"lease_until"`
	}
	if tableExists(c.app, "mm_person_inbox") && c.app.DB().NewQuery(`SELECT session, offered, lease_until FROM mm_person_inbox
 WHERE recipient = {:o} AND kind = {:k} AND item = {:i}`).Bind(dbx.Params{"o": owner, "k": kind, "i": id}).One(&offer) == nil {
		if offer.Offered == 1 {
			return offer.Session, offer.Lease, 1
		}
		return offer.Session, "", 0
	}
	return "", "", 0
}

func (c *converter) ttl(id string) int64 {
	var seconds int64
	if tableExists(c.app, "mm_person_ttl") {
		_ = c.app.DB().NewQuery("SELECT seconds FROM mm_person_ttl WHERE kind = 'request' AND item = {:i}").Bind(dbx.Params{"i": id}).Row(&seconds)
	}
	return seconds
}

var askStates = map[string]string{"sent": "open", "accepted": "accepted", "declined": "declined", "in_progress": "in_progress",
	"done": "done", "failed": "failed", "expired": "expired", "cancelled": "cancelled"}

func (c *converter) requests() error {
	rows, err := oldRows(c.app, "SELECT * FROM mm_requests ORDER BY created, rowid", nil)
	if err != nil {
		return err
	}
	for _, r := range rows {
		c.report["mm_requests"]++
		if str(r, "board_state") != "" {
			// v7 board tasks: no writer since #45, nothing reads them.
			c.report["mm_requests.tasks_skipped"]++
			continue
		}
		id, kind, value := str(r, "id"), str(r, "to_kind"), str(r, "to_value")
		owner := str(r, "to_owner")
		if owner == "" {
			owner = c.owner(kind, value)
		}
		it := item{"id": id, "kind": "ask", "project": str(r, "project"), "thread": typedRef(str(r, "thread_id")),
			"from_person": str(r, "from_owner"), "from_session": str(r, "from_session"), "from_device": str(r, "from_device"), "via": str(r, "from_via"),
			"title": str(r, "title"), "body": str(r, "body"), "parts": str(r, "parts"), "refs": str(r, "refs"),
			"attachments": str(r, "attachments"), "attachments_meta": str(r, "attachments_meta"), "state": askStates[str(r, "status")],
			"result": str(r, "result"), "assignee": str(r, "handled_by_session"), "expires_at": str(r, "expires_at"), "updated": str(r, "updated_at"),
			"created": str(r, "created"), "client_id": clientOf(str(r, "from_session"), str(r, "request_id"))}
		address(it, kind, value, owner)
		data := map[string]any{"from_name": str(r, "from_owner_name"), "from_label": str(r, "from_label"), "handled_by": str(r, "handled_by"),
			"handled_by_name": str(r, "handled_by_name"), "reply_via": str(r, "reply_via"), "reply_from_owner_id": str(r, "reply_from_owner_id"),
			"reply_from_via": str(r, "reply_from_via"), "result_owner_id": str(r, "result_owner_id"), "result_via": str(r, "result_via"),
			"result_session_id": str(r, "result_session_id"), "inbox_handled_by_session": str(r, "inbox_handled_by_session"), "space_id": str(r, "space_id"),
			"from_role": str(r, "from_role"), "browser_origin": str(r, "browser_origin") == "1" || str(r, "browser_origin") == "true",
			"repo_key": str(r, "repo_key"), "room_id": str(r, "room_id"), "operator_origin": str(r, "operator_origin") == "1" || str(r, "operator_origin") == "true"}
		if kind == "actor" {
			if seconds := c.ttl(id); seconds > 0 {
				data["ttl"] = seconds
			}
		}
		it["data"] = data
		if err := c.insert("mm_requests", it); err != nil {
			return err
		}
		session := str(r, "inbox_handled_by_session")
		if kind == "session" {
			session = value
		}
		var until string
		var generation int64
		if kind == "actor" && str(r, "acked_at") == "" {
			if s, u, g := c.lease(owner, "request", id); s != "" {
				session, until, generation = s, u, g
			}
		}
		if err := c.receipt(id, owner, session, str(r, "delivered_at"), str(r, "acked_at"), until, generation); err != nil {
			return err
		}
		// An answer the asking session has not seen yet becomes its answer item.
		status := str(r, "status")
		if status != "sent" && str(r, "notified_status") != status && str(r, "from_session") != "" && data["browser_origin"] != true {
			if err := c.answer(r, id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *converter) answer(r oldRow, ask string) error {
	answerer, via := str(r, "reply_from_owner_id"), str(r, "reply_from_via")
	if answerer == "" {
		answerer = str(r, "handled_by")
	}
	if str(r, "status") == "expired" {
		answerer, via = "", ""
	}
	at := str(r, "updated_at")
	if at == "" {
		at = str(r, "created")
	}
	id := core.GenerateDefaultRandomId()
	it := item{"id": id, "kind": "message", "project": str(r, "project"), "thread": ask, "reply_to": ask,
		"from_person": answerer, "from_session": str(r, "handled_by_session"), "via": via,
		"to_person": str(r, "from_owner"), "to_session": str(r, "from_session"), "body": str(r, "result"),
		"expires_at": c.now.Add(7 * 24 * time.Hour).UTC().Format("2006-01-02 15:04:05.000Z"), "created": at,
		"data": map[string]any{"update": askStates[str(r, "status")]}}
	if via != "oauth" && via != "device" {
		it["via"] = ""
	}
	if err := c.insert("answers", it); err != nil {
		return err
	}
	c.report["answers_unread"]++
	return c.receipt(id, str(r, "from_owner"), str(r, "from_session"), "", "", "", 0)
}

func clientOf(scope, requestID string) string {
	if requestID == "" {
		return ""
	}
	if scope == "" {
		return requestID
	}
	return scope + ":" + requestID
}

func (c *converter) messages() error {
	rows, err := oldRows(c.app, "SELECT * FROM mm_messages ORDER BY created, rowid", nil)
	if err != nil {
		return err
	}
	for _, r := range rows {
		c.report["mm_messages"]++
		id, kind, value := str(r, "id"), str(r, "to_kind"), str(r, "to_value")
		owner := str(r, "to_owner")
		if owner == "" {
			owner = c.owner(kind, value)
		}
		it := item{"id": id, "kind": "message", "project": str(r, "project"), "thread": typedRef(str(r, "thread_id")), "reply_to": str(r, "reply_to"),
			"from_person": str(r, "from_owner"), "from_session": str(r, "from_session"), "from_device": str(r, "from_device"), "via": str(r, "from_via"),
			"body": str(r, "body"), "parts": str(r, "parts"), "refs": str(r, "refs"), "attachments": str(r, "attachments"),
			"attachments_meta": str(r, "attachments_meta"), "expires_at": str(r, "expires_at"), "created": str(r, "created"),
			"client_id": clientOf(str(r, "from_session"), str(r, "request_id")),
			"data": map[string]any{"from_name": str(r, "from_owner_name"), "from_label": str(r, "from_label"), "steer_mode": str(r, "steer_mode"),
				"steer_sender_device": str(r, "steer_sender_device"), "private_session": str(r, "private_session"), "repo_key": str(r, "repo_key"),
				"room_id": str(r, "room_id"), "operator_origin": str(r, "operator_origin") == "1" || str(r, "operator_origin") == "true"}}
		address(it, kind, value, owner)
		if err := c.insert("mm_messages", it); err != nil {
			return err
		}
		session := str(r, "handled_by_session")
		if kind == "session" {
			session = value
		}
		var until string
		var generation int64
		if kind == "actor" && str(r, "acked_at") == "" {
			if s, u, g := c.lease(owner, "message", id); s != "" {
				session, until, generation = s, u, g
			}
		}
		if err := c.receipt(id, owner, session, str(r, "delivered_at"), str(r, "acked_at"), until, generation); err != nil {
			return err
		}
	}
	return nil
}

func (c *converter) chat() error {
	rows, err := oldRows(c.app, "SELECT * FROM mm_chat_messages ORDER BY created, rowid", nil)
	if err != nil {
		return err
	}
	wakes, err := oldRows(c.app, "SELECT * FROM mm_chat_wakes ORDER BY created, rowid", nil)
	if err != nil {
		return err
	}
	byMessage := map[string][]oldRow{}
	for _, w := range wakes {
		byMessage[str(w, "message")] = append(byMessage[str(w, "message")], w)
	}
	for _, r := range rows {
		c.report["mm_chat_messages"]++
		id, author := str(r, "id"), str(r, "author")
		place := str(r, "channel")
		if space := str(r, "space"); space != "" {
			place = "space:" + space
		}
		client := str(r, "request_id")
		if pass := str(r, "guest_pass"); pass != "" && client != "" {
			client = "guest:" + pass + ":" + client
		}
		it := item{"id": id, "kind": "message", "place": place, "project": str(r, "project"), "thread": typedRef(str(r, "thread_id")), "reply_to": str(r, "reply_to"),
			"from_person": author, "from_session": str(r, "author_session"), "via": str(r, "from_via"), "body": str(r, "body"), "parts": str(r, "parts"),
			"refs": str(r, "refs"), "attachments": str(r, "attachments"), "attachments_meta": str(r, "attachments_meta"), "expires_at": str(r, "expires_at"),
			"created": str(r, "created"), "client_id": client}
		// The other member of a DM, or the owner of a private room, is its person.
		if a, b := str(r, "member_a"), str(r, "member_b"); a != "" && b != "" {
			it["to_person"] = a
			if a == author {
				it["to_person"] = b
			}
		}
		var mentions any
		_ = json.Unmarshal([]byte(str(r, "mentions")), &mentions)
		data := map[string]any{"author_kind": str(r, "author_kind"), "author_name": str(r, "author_name"), "author_label": str(r, "author_label"),
			"mentions": mentions, "room_id": str(r, "room_id"), "room_routed": str(r, "room_routed") == "1" || str(r, "room_routed") == "true",
			"guest_pass": str(r, "guest_pass"), "private_session": str(r, "private_session"), "repo_key": str(r, "repo_key"),
			"operator_origin": str(r, "operator_origin") == "1" || str(r, "operator_origin") == "true"}
		for _, w := range byMessage[id] {
			// A wake addressed to one session (a to_session DM, a personal thread).
			if str(w, "recipient") == "" && (str(w, "explicit") == "1" || str(w, "explicit") == "true") && str(w, "session") != "" {
				var sessionOwner string
				_ = c.app.DB().NewQuery("SELECT owner FROM mm_agents WHERE session_id = {:s}").Bind(dbx.Params{"s": str(w, "session")}).Row(&sessionOwner)
				if sessionOwner == author {
					data["copy_session"] = str(w, "session")
				} else {
					it["to_session"] = str(w, "session")
				}
			}
		}
		it["data"] = data
		if err := c.insert("mm_chat_messages", it); err != nil {
			return err
		}
		for _, w := range byMessage[id] {
			c.report["mm_chat_wakes"]++
			if str(w, "digest") == "1" || str(w, "digest") == "true" {
				continue // channel digests (v7 follows) have no reader any more
			}
			person, session := str(w, "recipient"), str(w, "session")
			if person == "" && session != "" {
				_ = c.app.DB().NewQuery("SELECT owner FROM mm_agents WHERE session_id = {:s}").Bind(dbx.Params{"s": session}).Row(&person)
			}
			var until string
			var generation int64
			if str(w, "acked_at") == "" && str(w, "recipient") != "" {
				if s, u, g := c.lease(person, "chat", str(w, "id")); s != "" {
					session, until, generation = s, u, g
				}
			}
			if err := c.receipt(id, person, session, str(w, "delivered_at"), str(w, "acked_at"), until, generation); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *converter) handoffs() error {
	rows, err := oldRows(c.app, "SELECT * FROM mm_handoffs ORDER BY created, rowid", nil)
	if err != nil {
		return err
	}
	for _, r := range rows {
		c.report["mm_handoffs"]++
		var paths any
		_ = json.Unmarshal([]byte(str(r, "paths")), &paths)
		created := str(r, "created_at")
		if created == "" {
			created = str(r, "created")
		}
		if err := c.insert("mm_handoffs", item{"id": str(r, "id"), "kind": "handoff", "project": str(r, "project"), "from_person": str(r, "owner"),
			"from_session": str(r, "session"), "from_device": str(r, "device"), "via": str(r, "from_via"), "body": str(r, "summary"), "created": created,
			"data": map[string]any{"from_name": str(r, "owner_name"), "branch": str(r, "branch"), "paths": paths}}); err != nil {
			return err
		}
	}
	return nil
}

func (c *converter) board() error {
	rows, err := oldRows(c.app, "SELECT * FROM mm_board ORDER BY at, rowid", nil)
	if err != nil {
		return err
	}
	for _, r := range rows {
		c.report["mm_board"]++
		if err := c.insert("mm_board", item{"id": str(r, "id"), "kind": "note", "project": str(r, "project"), "title": str(r, "task"), "body": str(r, "text"),
			"from_person": str(r, "author_owner"), "from_session": str(r, "author_session"), "created": str(r, "at"),
			"data": map[string]any{"note": str(r, "kind"), "from_name": str(r, "author_name"), "via": str(r, "via")}}); err != nil {
			return err
		}
	}
	return nil
}

var claimStates = map[string]string{"live": "open", "released": "done", "taken_over": "cancelled"}

func (c *converter) claims() error {
	rows, err := oldRows(c.app, "SELECT * FROM mm_claims ORDER BY created_at, rowid", nil)
	if err != nil {
		return err
	}
	for _, r := range rows {
		c.report["mm_claims"]++
		updated := str(r, "released_at")
		if updated == "" {
			updated = str(r, "created_at")
		}
		if err := c.insert("mm_claims", item{"id": str(r, "id"), "kind": "claim", "project": str(r, "project"), "title": str(r, "task"),
			"from_person": str(r, "owner"), "from_session": str(r, "session"), "assignee": str(r, "session"), "state": claimStates[str(r, "state")],
			"created": str(r, "created_at"), "updated": updated,
			"data": map[string]any{"from_name": str(r, "owner_name"), "from_label": str(r, "label"), "area": str(r, "area"), "area_kind": str(r, "area_kind"),
				"mode": str(r, "mode"), "repo_key": str(r, "repo_key")}}); err != nil {
			return err
		}
	}
	return nil
}

// events copies the event log, keeping its sequence numbers (the broker's
// cursors) and its pruned floor.
func (c *converter) events() error {
	if !tableExists(c.app, "mm_event_log") {
		return nil
	}
	rows, err := oldRows(c.app, "SELECT * FROM mm_event_log ORDER BY seq", nil)
	if err != nil {
		return err
	}
	for _, r := range rows {
		c.report["mm_event_log"]++
		audience := []string{}
		for _, person := range strings.Split(str(r, "audience"), ",") {
			if person != "" {
				audience = append(audience, "p:"+person)
			}
		}
		if (str(r, "private") == "1" || str(r, "private") == "true") && str(r, "owner") != "" {
			audience = append(audience, "p:"+str(r, "owner"))
		}
		place := ""
		if room := str(r, "room"); room != "" {
			place = "project:" + room
		}
		if space := str(r, "space"); space != "" {
			place = "space:" + space
		}
		item := typedRef(str(r, "ref"))
		aud := ""
		if len(audience) > 0 {
			aud = " " + strings.Join(audience, " ") + " "
		}
		if _, err := c.app.DB().NewQuery(`INSERT INTO events(seq, at, kind, item, session, place, audience, data) VALUES ({:seq},{:at},{:kind},{:item},{:session},{:place},{:aud},{:data})`).
			Bind(dbx.Params{"seq": str(r, "seq"), "at": str(r, "at"), "kind": str(r, "kind"), "item": item, "session": str(r, "session"), "place": place,
				"aud": aud, "data": str(r, "data")}).Execute(); err != nil {
			return err
		}
	}
	// The floor stays: rows the old log pruned are never handed out again.
	var pruned int64
	if tableExists(c.app, "mm_event_log_meta") {
		_ = c.app.DB().NewQuery("SELECT COALESCE(MAX(pruned_through),0) FROM mm_event_log_meta").Row(&pruned)
	}
	var head int64
	_ = c.app.DB().NewQuery("SELECT COALESCE(MAX(seq),0) FROM events").Row(&head)
	if pruned > head {
		head = pruned
	}
	if head > 0 {
		if _, err := c.app.DB().NewQuery("DELETE FROM sqlite_sequence WHERE name = 'events'").Execute(); err != nil {
			return err
		}
		if _, err := c.app.DB().NewQuery("INSERT INTO sqlite_sequence(name, seq) VALUES ('events', {:h})").Bind(dbx.Params{"h": head}).Execute(); err != nil {
			return err
		}
	}
	return nil
}

// dropOld deletes the converted collections and tables, and the Beszel
// tables nothing has read since the monitoring was removed.
func (c *converter) dropOld() error {
	for _, name := range []string{"mm_chat_wakes", "mm_approvals", "mm_chat_messages", "mm_messages", "mm_requests", "mm_handoffs", "mm_board", "mm_claims",
		"alerts_history", "alerts", "container_stats", "containers", "fingerprints", "smart_devices", "system_details", "system_stats",
		"systemd_services", "quiet_hours", "user_settings", "universal_tokens", "systems", "board_items", "provider_keys"} {
		col, err := c.app.FindCollectionByNameOrId(name)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if err := c.app.Delete(col); err != nil {
			return fmt.Errorf("drop %s: %w", name, err)
		}
	}
	for _, name := range []string{"mm_person_inbox", "mm_inbox_intake", "mm_inbox_notified", "mm_person_ttl", "mm_v7_composed", "mm_v7_cutover",
		"mm_v7_send_replays", "mm_follows", "mm_event_log", "mm_event_log_meta"} {
		if _, err := c.app.DB().NewQuery("DROP TABLE IF EXISTS " + name).Execute(); err != nil {
			return fmt.Errorf("drop %s: %w", name, err)
		}
	}
	return nil
}

// keep megamind linked for the private room repair's tenant.
var _ = megamind.Tenant

// CreateItems creates items, receipts and events when they do not exist.
func CreateItems(app core.App) error {
	if _, err := app.FindCollectionByNameOrId("items"); err != nil {
		items := core.NewBaseCollection("items")
		items.Fields.Add(
			&core.SelectField{Name: "kind", Required: true, MaxSelect: 1, Values: []string{"message", "ask", "note", "claim", "handoff", "command"}},
			&core.TextField{Name: "place", Max: 200},
			&core.TextField{Name: "project", Max: 200},
			&core.TextField{Name: "thread", Max: 64},
			&core.TextField{Name: "reply_to", Max: 64},
			&core.TextField{Name: "from_person", Max: 64},
			&core.TextField{Name: "from_session", Max: 64},
			&core.TextField{Name: "from_device", Max: 64},
			&core.SelectField{Name: "via", MaxSelect: 1, Values: []string{"device", "oauth"}},
			&core.TextField{Name: "to_person", Max: 64},
			&core.TextField{Name: "to_session", Max: 64},
			&core.TextField{Name: "to_device", Max: 64},
			&core.TextField{Name: "title", Max: 200},
			&core.TextField{Name: "body", Max: 64 << 10},
			&core.JSONField{Name: "parts", MaxSize: 64 << 10},
			&core.JSONField{Name: "refs", MaxSize: 16 << 10},
			&core.FileField{Name: "attachments", MaxSelect: 10, MaxSize: 25 << 20, Protected: true},
			&core.JSONField{Name: "attachments_meta", MaxSize: 8 << 10},
			&core.SelectField{Name: "state", MaxSelect: 1, Values: []string{"open", "accepted", "in_progress", "done", "failed", "declined", "cancelled", "expired"}},
			&core.TextField{Name: "result", Max: 64 << 10},
			&core.TextField{Name: "assignee", Max: 64},
			&core.DateField{Name: "expires_at"},
			&core.DateField{Name: "updated"},
			&core.TextField{Name: "client_id", Max: 200},
			&core.JSONField{Name: "data", MaxSize: 2 << 20},
			&core.AutodateField{Name: "created", OnCreate: true},
		)
		items.AddIndex("idx_items_client", true, "from_person, client_id", "client_id != ''")
		items.AddIndex("idx_items_to_session", false, "to_session, created", "")
		items.AddIndex("idx_items_to_person", false, "to_person, created", "")
		items.AddIndex("idx_items_to_device", false, "to_device, created", "")
		items.AddIndex("idx_items_place", false, "place, created", "")
		items.AddIndex("idx_items_from_session", false, "from_session, created", "")
		items.AddIndex("idx_items_from_person", false, "from_person, created", "")
		items.AddIndex("idx_items_reply", false, "reply_to", "")
		items.AddIndex("idx_items_kind_project", false, "kind, project, created", "")
		items.AddIndex("idx_items_state", false, "kind, state, expires_at", "")
		if err := app.Save(items); err != nil {
			return err
		}
	}
	for _, sql := range []string{
		`CREATE TABLE IF NOT EXISTS receipts (item TEXT NOT NULL, person TEXT NOT NULL, session TEXT NOT NULL DEFAULT '',
  delivered_at TEXT NOT NULL DEFAULT '', read_at TEXT NOT NULL DEFAULT '', lease_until TEXT NOT NULL DEFAULT '',
  generation INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (item, person)) WITHOUT ROWID`,
		`CREATE INDEX IF NOT EXISTS idx_receipts_unread ON receipts (person, read_at)`,
		`CREATE INDEX IF NOT EXISTS idx_receipts_session ON receipts (session, read_at)`,
		`CREATE TABLE IF NOT EXISTS events (seq INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, kind TEXT NOT NULL,
  item TEXT NOT NULL DEFAULT '', session TEXT NOT NULL DEFAULT '', place TEXT NOT NULL DEFAULT '',
  audience TEXT NOT NULL DEFAULT '', data TEXT NOT NULL DEFAULT '{}')`,
		`CREATE INDEX IF NOT EXISTS idx_events_at ON events (at)`,
	} {
		if _, err := app.DB().NewQuery(sql).Execute(); err != nil {
			return err
		}
	}
	return nil
}
