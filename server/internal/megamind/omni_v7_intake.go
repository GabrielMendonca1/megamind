package megamind

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

const omniIntakeLease = time.Minute

type omniIntakeRow struct {
	Session    string `db:"session"`
	Device     string `db:"device"`
	Generation int64  `db:"generation"`
	Expires    string `db:"expires_at"`
	State      string `db:"state"`
}

func omniIntakeParams(s omniScope, agent *core.Record, entry omniReceiptEntry) dbx.Params {
	return dbx.Params{"owner": s.user.Id, "kind": entry.Kind, "id": entry.ID, "session": agent.GetString("session_id"), "device": s.device.Id}
}

const omniIntakeKey = `recipient = {:owner} AND kind = {:kind} AND item = {:id} AND version = {:version}`

func omniIntakeRecord(s omniScope, entry omniReceiptEntry) (*core.Record, error) {
	switch entry.Kind {
	case "chat", "message", "request", "task":
		r, err := s.app.FindRecordById(omniInboxCollection(entry.Kind), entry.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return r, err
	}
	return nil, nil
}

func omniIntakeAllowed(s omniScope, agent, r *core.Record, now time.Time, devicePreselected bool) (bool, error) {
	if agent.GetString("agent_protocol") != "v7" || !omniV7Harness(agent.GetString("harness")) || agent.GetBool("closed") || agent.GetDateTime("last_seen").Time().Before(now.Add(-omniIdleWindow)) || !r.GetDateTime("acked_at").IsZero() {
		return false, nil
	}
	var owner, project string
	if r.Collection().Name == "mm_chat_wakes" {
		if r.GetBool("digest") {
			return false, nil
		}
		m, err := s.app.FindRecordById("mm_chat_messages", r.GetString("message"))
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !omniChatMessageVisible(s.app, m, s.user.Id) || (!omniChatPersonWake(m, r) && !m.GetDateTime("expires_at").Time().After(now)) {
			return false, nil
		}
		if member, err := omniIntakeAuthorMember(s.app, m.GetString("author")); err != nil || !member {
			return false, err
		}
		if r.GetBool("explicit") && r.GetString("recipient") == "" && omniSessionStatus(agent, now) != "closed" {
			return r.GetString("session") == agent.GetString("session_id"), nil
		}
		owner, project = r.GetString("recipient"), m.GetString("project")
		if omniChatPersonWake(m, r) {
			if owner != s.user.Id {
				return false, nil
			}
			winner, err := omniFindPersonSession(s.app, m, owner, "chat", r.Id, now)
			return winner != nil && winner.Id == agent.Id, err
		}
		if owner == "" {
			origin, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": r.GetString("session")})
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			owner = origin.GetString("owner")
		}
	} else {
		if r.GetString("to_kind") != "actor" && !r.GetDateTime("expires_at").Time().After(now) {
			return false, nil
		}
		if r.GetString("board_state") != "" && (!omniCollab(s.app) || r.GetString("board_state") != "open") {
			return false, nil
		}
		// An accepted request stays unacked only after its person accepted it
		// in the app; a session still has to take it.
		if r.Collection().Name == "mm_requests" && r.GetString("status") != "sent" && r.GetString("status") != "accepted" {
			return false, nil
		}
		if member, err := omniIntakeAuthorMember(s.app, r.GetString("from_owner")); err != nil || !member {
			return false, err
		}
		// Recheck private rooms even on a receipt issued before a visibility change.
		if r.GetString("board_state") != "" {
			if hidden, err := omniTaskRoomHidden(s.app, r.Id, s.user.Id); err != nil || hidden {
				return false, err
			}
		}
		if r.GetString("to_kind") != "actor" {
			if omniSessionStatus(agent, now) == "closed" || !omniItemAddressed(r, agent.GetString("session_id"), s.device.Id, s.user.Id, agent.GetString("project")) {
				return false, nil
			}
			if r.GetString("to_kind") == "device" && !devicePreselected {
				stamped := omniStampedParts(r)
				a, err := omniFindDeviceSession(s.app, s.device.Id, r.GetString("project"), now, stamped, stamped)
				return a != nil && a.Id == agent.Id, err
			}
			return true, nil
		}
		owner = r.GetString("to_value")
		if owner != s.user.Id {
			return false, nil
		}
		winner, err := omniFindPersonSession(s.app, r, owner, omniPersonRecordKind(r), r.Id, now)
		return winner != nil && winner.Id == agent.Id, err
	}
	if owner != s.user.Id || omniSessionStatus(agent, now) == "closed" {
		return false, nil
	}
	winner, err := omniFindInboxSession(s.app, owner, project, now)
	return winner != nil && winner.Id == agent.Id, err
}

func omniReserveIntake(s omniScope, agent, r *core.Record, entry omniReceiptEntry, now time.Time) (int64, error) {
	// The inbox snapshot already selected device winners in this transaction.
	allowed, err := omniIntakeAllowed(s, agent, r, now, true)
	if err != nil || !allowed {
		return 0, err
	}
	p := omniIntakeParams(s, agent, entry)
	p["version"] = omniIntakeVersionOf(entry.Kind, r)
	p["now"], p["expiry"] = omniDate(now), omniDate(now.Add(omniIntakeLease))
	_, err = s.app.DB().NewQuery(`INSERT INTO mm_inbox_intake (recipient,kind,item,version,session,device,generation,expires_at,state)
 VALUES ({:owner},{:kind},{:id},{:version},{:session},{:device},1,{:expiry},'reserved')
 ON CONFLICT (recipient,kind,item,version) DO UPDATE SET session=excluded.session,device=excluded.device,
 generation=mm_inbox_intake.generation+1,expires_at=excluded.expires_at,state='reserved'
 WHERE mm_inbox_intake.state != 'committed' AND (mm_inbox_intake.state = 'fenced' OR mm_inbox_intake.expires_at <= {:now}
  OR mm_inbox_intake.session != excluded.session OR mm_inbox_intake.device != excluded.device)`).Bind(p).Execute()
	if err != nil {
		return 0, err
	}
	var row omniIntakeRow
	err = s.app.DB().NewQuery(`SELECT session,device,generation,expires_at,state FROM mm_inbox_intake WHERE ` + omniIntakeKey).Bind(p).One(&row)
	if err != nil || row.State != "reserved" {
		return 0, err
	}
	return row.Generation, nil
}

func omniAckIntake(s omniScope, agent *core.Record, entry omniReceiptEntry) (string, error) {
	const fenced = "fenced"
	raw, _, _ := strings.Cut(strings.TrimPrefix(entry.Status, "i:"), ":")
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 {
		return fenced, nil
	}
	p := omniIntakeParams(s, agent, entry)
	version := omniIntakeReceiptVersion(entry)
	p["version"] = version
	var row omniIntakeRow
	err = s.app.DB().NewQuery(`SELECT session,device,generation,expires_at,state FROM mm_inbox_intake WHERE ` + omniIntakeKey).Bind(p).One(&row)
	if errors.Is(err, sql.ErrNoRows) {
		return fenced, nil
	}
	if err != nil {
		return "", err
	}
	if row.Generation != n || row.Session != p["session"] || row.Device != p["device"] {
		return fenced, nil
	}
	if row.State == "committed" {
		return row.State, nil
	}
	if row.State == fenced {
		return fenced, nil
	}
	mode, err := omniRouting(s.app)
	if err != nil {
		return "", err
	}
	now := time.Now() // The transaction already owns the SQLite writer lock.
	allowed := false
	var r *core.Record
	if mode == omniRoutingV7 && row.Expires > omniDate(now) {
		r, err = omniIntakeRecord(s, entry)
		if err != nil {
			return "", err
		}
		if r != nil && omniIntakeVersionOf(entry.Kind, r) == version {
			allowed, err = omniIntakeAllowed(s, agent, r, now, false)
			if err != nil {
				return "", err
			}
		}
	}
	now = time.Now()
	if !allowed || row.Expires <= omniDate(now) {
		_, err = s.app.DB().NewQuery(`UPDATE mm_inbox_intake SET state='fenced' WHERE ` + omniIntakeKey).Bind(p).Execute()
		return fenced, err
	}
	if err = omniAckInboxItem(s.app, r, agent, now, "intake"); err != nil {
		return "", err
	}
	_, err = s.app.DB().NewQuery(`UPDATE mm_inbox_intake SET state='committed' WHERE ` + omniIntakeKey).Bind(p).Execute()
	return "committed", err
}

func omniToolIntake(s omniScope, agent *core.Record, args map[string]any) (any, *omniFailure) {
	var items []map[string]any
	receipt := []omniReceiptEntry{}
	session := agent.GetString("session_id")
	base := s.app
	err := s.app.RunInTransaction(func(tx core.App) error {
		s.app = tx
		current, err := tx.FindRecordById("mm_agents", agent.Id)
		if err != nil {
			return err
		}
		limit := min(omniArgInt(args, "limit", omniInboxPageSize), omniAckBatch)
		entries, f := omniInboxEntries(s, current, limit, false, true)
		if f != nil {
			return f
		}
		items = make([]map[string]any, 0, len(entries))
		now := time.Now()
		for _, entry := range entries {
			item := omniInboxItem(tx, entry, session)
			if item == nil {
				continue
			}
			r := omniReceiptItem(entry)
			record, err := omniIntakeRecord(s, r)
			if err != nil {
				return err
			}
			if record != nil && !record.GetBool("digest") {
				generation, err := omniReserveIntake(s, current, record, r, now)
				if err != nil {
					return err
				}
				if generation == 0 {
					continue
				}
				if omniIsPersonOffer(entry) {
					if err := omniRenewPersonDeadline(tx, r.Kind, r.ID, now, item); err != nil {
						return err
					}
				}
				version := omniIntakeVersionOf(r.Kind, record)
				r.Status = "i:" + strconv.FormatInt(generation, 10) + ":" + strconv.Itoa(version)
				item["id"], item["version"], item["generation"] = r.ID, version, generation
			}
			for _, field := range []string{"to_kind", "to", "project", "routed"} {
				if v, ok := entry[field]; ok {
					item[field] = v
				}
			}
			omniWithLabelFields(tx, item, entry, s.user.Id)
			if r.Kind == "request_update" {
				// Raw updates retain the original request address for legacy clients.
				item["to_kind"], item["to"] = "session", session
			}
			if omniArgReadKinds(args["kinds"]) && entry["chat_kind"] == "channel" {
				item["kind"] = "channel"
			}
			items = append(items, item)
			receipt = append(receipt, r)
		}
		return nil
	})
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	out := map[string]any{"items": items, "cursor": omniEncodeReceipt(s, session, receipt)}
	if !omniChatIsDesktop(agent) {
		if held := omniHeldForProjects(base, agent.GetString("owner"), time.Now()); len(held) > 0 {
			out["waiting_for_project"] = held
		}
	}
	return out, nil
}

func omniIntakeVersionOf(kind string, r *core.Record) int {
	if kind == "task" {
		return r.GetInt("revision")
	}
	return 1
}

func omniIntakeReceiptVersion(e omniReceiptEntry) int {
	_, raw, hasVersion := strings.Cut(strings.TrimPrefix(e.Status, "i:"), ":")
	if !hasVersion {
		return 1
	}
	version, _ := strconv.Atoi(raw)
	return version
}

// field comes from a fixed server-side column name, never from the wire.
func omniIntakeMemberFilter(field string) string {
	return "(" + field + " = '' OR " + field + " IN (SELECT id FROM users WHERE role IN ('user','admin','readonly')))"
}

// Device rows in a session's feed can specify only its project or no project.
// Compute the four possible winners from one snapshot before bounding the feed.
func omniDeviceIntakeBranch(s omniScope, agent *core.Record, now time.Time, intake bool) (string, error) {
	if intake && !omniEligibleInboxSession(agent, now) {
		return "1 = 0", nil
	}
	candidates, err := omniDeviceCandidates(s.app, s.device.Id, now)
	if err != nil {
		return "", err
	}
	var branches []string
	for _, stamped := range []bool{false, true} {
		if stamped && !intake {
			continue
		}
		predicate := omniStampedPartsSQL("parts")
		if !stamped {
			predicate = "NOT (" + predicate + ")"
		}
		for _, scope := range []struct{ project, filter string }{{"", "project = ''"}, {agent.GetString("project"), "project = {:project}"}} {
			winner := omniPickDeviceSession(candidates, scope.project, now, stamped, stamped)
			if winner != nil && winner.Id == agent.Id {
				branches = append(branches, "("+predicate+" AND "+scope.filter+")")
			}
		}
	}
	if len(branches) == 0 {
		return "1 = 0", nil
	}
	return "(" + strings.Join(branches, " OR ") + ")", nil
}

func omniIntakeAuthorMember(app core.App, id string) (bool, error) {
	// A legacy delivery can have no attested sender. Its projected Parts are
	// data, but it remains a readable delivery for compatibility.
	if id == "" {
		return true, nil
	}
	user, err := app.FindRecordById("users", id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch user.GetString("role") {
	case "user", "admin", "readonly":
		return true, nil
	}
	return false, nil
}
