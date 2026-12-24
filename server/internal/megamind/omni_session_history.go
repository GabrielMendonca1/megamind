package megamind

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// This is a view of retained records, not an audit log. Requests retain only
// their latest reply; closed sessions have no dedicated close timestamp in v6.
type omniSessionHistoryItem struct {
	Kind        string            `json:"kind"`
	At          string            `json:"at"`
	ID          string            `json:"id"`
	Title       string            `json:"title,omitempty"`
	Body        string            `json:"body,omitempty"`
	Status      string            `json:"status,omitempty"`
	Channel     string            `json:"channel,omitempty"`
	FromOwnerID string            `json:"from_owner_id,omitempty"`
	FromVia     string            `json:"from_via,omitempty"`
	From        map[string]any    `json:"from,omitempty"`
	Steer       map[string]any    `json:"steer,omitempty"`
	Ref         string            `json:"ref,omitempty"`
	ToSessionID string            `json:"to_session_id,omitempty"`
	To          map[string]string `json:"to,omitempty"`
	ReplyRef    string            `json:"reply_ref,omitempty"`
	FromSelf    bool              `json:"from_self,omitempty"`
}

// GET /sessions/{session_id}/history. Public presence/requests/handoffs have
// partner-wide visibility, but chat keeps the caller's own DM membership.
func omniSessionHistoryRoute(e *core.RequestEvent) error {
	user, _, f := omniDeviceUser(e)
	if f != nil {
		user, f = omniBrowserUser(e)
	}
	if f != nil {
		return omniWriteError(e, f)
	}
	sessionID := e.Request.PathValue("session_id")
	if !omniUUID.MatchString(sessionID) {
		return omniError(e, "invalid_request")
	}
	query := e.Request.URL.Query()
	limit := 50
	if query.Has("limit") {
		var err error
		limit, err = strconv.Atoi(query.Get("limit"))
		if err != nil || limit < 1 || limit > 200 {
			return omniError(e, "invalid_request")
		}
	}
	var before time.Time
	if query.Has("before") {
		var err error
		before, err = time.Parse(time.RFC3339Nano, query.Get("before"))
		if err != nil {
			return omniError(e, "invalid_request")
		}
	}

	var cursorAt time.Time
	var cursorKind, cursorID string
	if query.Has("cursor") {
		var ok bool
		cursorAt, cursorKind, cursorID, ok = omniParseHistoryCursor(query.Get("cursor"))
		if !ok {
			return omniError(e, "invalid_request")
		}
	}
	out, f := omniSessionHistoryQuery(e.App, user, sessionID, limit, before, cursorAt, cursorKind, cursorID, false)
	if f != nil {
		return omniWriteError(e, f)
	}
	return e.JSON(http.StatusOK, out)
}

func omniParseHistoryCursor(raw string) (time.Time, string, string, bool) {
	if len(raw) > 256 {
		return time.Time{}, "", "", false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	parts := strings.Split(string(decoded), "|")
	if err != nil || len(parts) != 3 {
		return time.Time{}, "", "", false
	}
	at, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil || at.IsZero() || !omniRecordID.MatchString(parts[2]) {
		return time.Time{}, "", "", false
	}
	switch parts[1] {
	case "registered", "closed", "handoff", "ask", "asked", "reply", "chat", "report", "steer":
	default:
		return time.Time{}, "", "", false
	}
	return at, parts[1], parts[2], true
}

// omniSessionHistory is the MCP form (read_session view=history).
func omniSessionHistory(app core.App, user *core.Record, sessionID string, limit int, cursor string) (map[string]any, *omniFailure) {
	var at time.Time
	var kind, id string
	if cursor != "" {
		var ok bool
		if at, kind, id, ok = omniParseHistoryCursor(cursor); !ok {
			f := omniFailHint("invalid_request", "Pass next_cursor exactly as returned.")
			f.Field, f.Expected = "cursor", "next_cursor from a previous answer"
			return nil, f
		}
	}
	return omniSessionHistoryQuery(app, user, sessionID, limit, time.Time{}, at, kind, id, true)
}

func omniSessionHistoryQuery(app core.App, user *core.Record, sessionID string, limit int, before, cursorAt time.Time, cursorKind, cursorID string, attestOwner bool) (map[string]any, *omniFailure) {
	items := make([]omniSessionHistoryItem, 0)
	var sessionOwner string
	add := func(kind string, r *core.Record, at time.Time, title, body, status, channel string) {
		if at.IsZero() || (!before.IsZero() && !at.Before(before)) {
			return
		}
		if !cursorAt.IsZero() && (at.After(cursorAt) || (at.Equal(cursorAt) &&
			(kind < cursorKind || (kind == cursorKind && r.Id >= cursorID)))) {
			return
		}
		item := omniSessionHistoryItem{Kind: kind, At: at.UTC().Format(time.RFC3339Nano),
			ID: r.Id, Title: title, Body: body, Status: status, Channel: channel}
		var owner string
		switch kind {
		case "report", "steer":
			owner = r.GetString("from_person")
			session := r.GetString("from_session")
			item.From = omniFrom("agent", omniHandleOfSession(app, session), itemDataString(r, "from_label"), session)
			item.Ref = r.Id
			toKind, toValue := itemAddress(r)
			if toKind == "session" {
				item.ToSessionID = toValue
			}
			if toKind == "actor" {
				// The destination is the address type, the person; a pane that
				// handled it later is extra metadata (to_session_id), never a
				// replacement. History only includes actor-addressed reports to
				// the viewer.
				item.To = map[string]string{"kind": "person", "handle": omniChatHandleOf(app, user)}
			}
			if item.ToSessionID == "" {
				if rc, ok := receiptOf(app, r.Id, r.GetString("to_person")); ok && rc.Read != "" {
					item.ToSessionID = omniVisibleSession(app, rc.Session)
				}
			}
			item.ReplyRef = r.GetString("thread")
			if via := r.GetString("via"); omniKnownSender(owner, via) {
				item.FromOwnerID, item.FromVia = owner, via
			}
			if kind == "steer" {
				item.Steer = map[string]any{"mode": itemDataString(r, "steer_mode")}
			}
		case "handoff":
			owner = r.GetString("from_person")
			if via := r.GetString("via"); omniKnownSender(owner, via) {
				item.FromOwnerID, item.FromVia = owner, via
			}
		case "ask", "asked":
			owner = r.GetString("from_person")
			if attestOwner && owner == user.Id && sessionOwner == user.Id {
				item.From = omniFrom("agent", "", itemDataString(r, "from_label"), r.GetString("from_session"))
			}
		case "reply":
			authorSession := r.GetString("assignee")
			if body != "" {
				owner = itemDataString(r, "result_owner_id")
				// Older results have no author session; don't infer it from the latest handler.
				authorSession = itemDataString(r, "result_session_id")
			} else {
				owner = omniRequestUpdateOwner(r)
			}
			if attestOwner && owner == user.Id && sessionOwner == user.Id {
				item.From = omniOwnedSessionFrom(app, authorSession, owner)
			}
		case "chat":
			owner = r.GetString("from_person")
		}
		item.FromSelf = omniSameOwner(owner, sessionOwner)
		items = append(items, item)
	}
	var session any
	agent, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionID})
	if err == nil {
		if agent.GetBool("hidden") && agent.GetString("owner") != user.Id {
			return nil, omniFail("not_found")
		}
		if attestOwner {
			sessionOwner = agent.GetString("owner")
		}
		session = omniAgentItem(agent, time.Now())
		add("registered", agent, agent.GetDateTime("registered_at").Time(), "", "", "", "")
		if agent.GetBool("closed") {
			// bye saves the agent after setting closed. updated is the best
			// available close time on the base schema (not last_seen).
			add("closed", agent, agent.GetDateTime("updated").Time(), "", "", "closed", "")
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, omniFail("upstream_unavailable")
	}

	type historySource struct{ filter, field, kind string }
	// Not the board tasks of a project the viewer does not see.
	board := " AND (place != 'board' OR " + boardSeesSQL("project", "u") + ")"
	// A task given with start_session is the prompt and the last words of a
	// session: like its transcript, its owner's alone.
	const ask = "kind = 'ask' AND (client_id NOT LIKE 'open:%' OR from_person = {:u}) AND "
	sources := []historySource{
		{"kind = 'handoff' AND from_session = {:s}", "created", "handoff"},
		{ask + "from_session = {:s}" + board, "created", "ask"},
		{ask + "to_session = {:s}", "created", "asked"},
		{ask + "assignee = {:s}" + board, "updated", "reply"},
		{"kind = 'message' AND place != '' AND from_session = {:s} AND (place = {:group} OR instr(place, {:dm}) > 0)", "created", "chat"},
	}
	// Direct traffic is not part of a colleague's presence projection. Keep
	// private pane origins out even when the viewer owns the receiving session.
	if attestOwner && err == nil && agent.GetString("owner") == user.Id {
		const ownDirect = "kind = 'message' AND place = '' AND json_extract(data, '$.update') IS NULL AND from_person = {:u} AND COALESCE(json_extract(data, '$.private_session'), '') = ''"
		const ownSession = "(to_session != '' AND (to_session = {:s} OR from_session = {:s}) AND to_session IN (SELECT session_id FROM mm_agents WHERE owner = {:u}))"
		const ownPerson = "(to_session = '' AND to_device = '' AND to_person = {:u} AND from_session = {:s})"
		sources = append(sources,
			historySource{ownDirect + " AND (" + ownSession + " OR " + ownPerson + ") AND json_extract(data, '$.steer_mode') IS NULL", "created", "report"},
			historySource{ownDirect + " AND " + ownSession + " AND json_extract(data, '$.steer_mode') IS NOT NULL", "created", "steer"})
	}
	for _, source := range sources {
		filter := source.filter
		params := dbx.Params{"s": sessionID, "u": user.Id, "group": Tenant(app), "dm": ":" + user.Id}
		if !before.IsZero() {
			filter += " AND " + source.field + " < {:before}"
			// PB stores milliseconds. Round the exclusive bound up so a
			// fractional RFC3339 cursor never drops a matching stored row.
			bound := before.Truncate(time.Millisecond)
			if bound.Before(before) {
				bound = bound.Add(time.Millisecond)
			}
			params["before"] = omniDate(bound)
		}
		if !cursorAt.IsZero() {
			// Each source must apply the full keyset before LIMIT, including
			// the constant kind, or ties can hide the next eligible records.
			bound := cursorAt.Truncate(time.Millisecond)
			if bound.Before(cursorAt) {
				bound = bound.Add(time.Millisecond)
			}
			params["cursor_at"] = omniDate(bound)
			tie := ""
			if cursorAt.Equal(bound) {
				if source.kind > cursorKind {
					tie = " OR " + source.field + " = {:cursor_at}"
				} else if source.kind == cursorKind {
					tie = " OR (" + source.field + " = {:cursor_at} AND id < {:cursor_id})"
					params["cursor_id"] = cursorID
				}
			}
			filter += " AND (" + source.field + " < {:cursor_at}" + tie + ")"
		}
		var records []*core.Record
		err := app.RecordQuery(omniItems).Where(dbx.NewExp(filter, params)).OrderBy(source.field+" DESC", "id DESC").Limit(int64(limit + 1)).All(&records)
		if err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		for _, r := range records {
			title, body, status, channel := "", "", "", ""
			switch source.kind {
			case "report", "steer":
				body = r.GetString("body")
			case "handoff":
				body = r.GetString("body")
			case "ask", "asked", "reply":
				title, body, status = r.GetString("title"), r.GetString("body"), itemWireState(itemAsk, r.GetString("state"))
				if source.kind == "reply" {
					body = r.GetString("result")
				}
			case "chat":
				body, channel = r.GetString("body"), r.GetString("place")
			}
			add(source.kind, r, r.GetDateTime(source.field).Time(), title, body, status, channel)
		}
	}
	// Parse instead of comparing RFC3339 strings: fractional seconds have
	// variable width. The kind/id order makes equal instants deterministic.
	sort.Slice(items, func(i, j int) bool {
		a, _ := time.Parse(time.RFC3339Nano, items[i].At)
		b, _ := time.Parse(time.RFC3339Nano, items[j].At)
		if !a.Equal(b) {
			return a.After(b)
		}
		if items[i].Kind != items[j].Kind {
			return items[i].Kind < items[j].Kind
		}
		return items[i].ID > items[j].ID
	})
	var nextBefore, nextCursor any
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		nextBefore = last.At
		nextCursor = base64.RawURLEncoding.EncodeToString([]byte(last.At + "|" + last.Kind + "|" + last.ID))
	}
	return map[string]any{"session": session, "items": items, "next_before": nextBefore, "next_cursor": nextCursor}, nil
}

// omniVisibleSession returns id only when it names a known, non-hidden pane:
// handler metadata must never reveal a private pane.
func omniVisibleSession(app core.App, id string) string {
	if id == "" {
		return ""
	}
	agent, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": id})
	if err != nil || agent.GetBool("hidden") {
		return ""
	}
	return id
}
