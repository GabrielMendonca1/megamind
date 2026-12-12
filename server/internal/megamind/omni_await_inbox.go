package megamind

import (
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Resolve the caller's routing context once. Each probe uses only indexed
// existence checks; it does not project items, reserve delivery, or ack.
func omniV8InboxProbe(s omniScope, agent *core.Record, after string) func() bool {
	now := time.Now()
	mode, err := omniRouting(s.app)
	if err != nil {
		return func() bool { return false }
	}
	desktop, hidden := omniChatIsDesktop(agent), agent.GetBool("hidden")
	intake := !desktop && mode == omniRoutingV7 && agent.GetString("agent_protocol") == "v7"
	fallback := !desktop && !hidden && mode == omniRoutingV7 && !intake && !omniEligibleInboxSession(agent, now)
	person := !desktop && (mode == omniRoutingLegacy || ((intake || fallback) && !hidden))
	session := agent.GetString("session_id")
	params := dbx.Params{"s": session, "session": session, "owner": s.user.Id, "device": s.device.Id, "project": agent.GetString("project"), "after": after, "channel": omniChatChannel()}
	branches := append([]string(nil), omniPendingInboxBranches[:1]...)
	if !hidden {
		device := omniPendingInboxBranches[1]
		if !desktop && (mode == omniRoutingV7 || intake) {
			selection, err := omniDeviceIntakeBranch(s, agent, now, intake)
			if err != nil {
				selection = "1 = 0"
			}
			device += " AND " + selection
		}
		branches = append(branches, device)
	}
	var clauses []string
	add := func(table, filter string) {
		clauses = append(clauses, "EXISTS (SELECT 1 FROM "+table+" WHERE "+omniInboxSQL(filter)+")")
	}
	for _, row := range []struct{ table, kind, extra string }{
		{"mm_messages", "message", ""},
		{"mm_requests", "request", " AND board_state = '' AND status = 'sent'"},
		{"mm_requests", "request", " AND board_state = '' AND status = 'accepted'"},
	} {
		if desktop && (row.kind == "message" || strings.Contains(row.extra, "'accepted'")) {
			continue
		}
		pending := "acked_at = '' AND created > {:after}" + row.extra
		if intake {
			pending += " AND " + omniIntakeMemberFilter("from_owner")
		}
		if !desktop && mode != omniRoutingLegacy && !intake && !fallback {
			pending += " AND NOT (" + omniStampedPartsSQL("parts") + ")"
		}
		for _, branch := range branches {
			add(row.table, pending+" AND expires_at > {:now} AND ("+branch+")")
		}
		if person {
			add(row.table, pending+" AND "+omniPendingInboxBranches[2]+" AND "+omniPersonWinnerSQL(row.table, row.table, row.kind, row.table+".id", "{:owner}")+" = {:s}")
		}
	}
	if intake && person && omniCollab(s.app) {
		add("mm_requests", "acked_at = '' AND created > {:after} AND to_kind = 'actor' AND to_value = {:owner} AND board_state = 'open' AND "+omniVisibleTaskRoomSQL("owner")+" AND "+omniIntakeMemberFilter("from_owner")+" AND "+omniPersonWinnerSQL("mm_requests", "mm_requests", "task", "mm_requests.id", "{:owner}")+" = {:s}")
	}
	add("mm_requests", "from_session = {:s} AND status != 'sent' AND notified_status != status AND board_state = '' AND updated_at > {:after}")
	add("mm_approvals", "session = {:s} AND status != 'pending' AND notified_status != status AND COALESCE(NULLIF(decided_at,''),expires_at) > {:after}")
	add(omniCommands, "actor = {:owner} AND device = {:device} AND session_id = {:s} AND kind IN ('close','transcript') AND status IN ('queued','running') AND acked_at = '' AND expires_at > {:now} AND created > {:after}")
	if !desktop {
		const chat = "mm_chat_wakes JOIN mm_chat_messages m ON m.id = mm_chat_wakes.message"
		const pending = "mm_chat_wakes.acked_at = '' AND mm_chat_wakes.created > {:after}"
		const audience = " AND (m.channel = {:channel} OR m.member_a = {:owner} OR m.member_b = {:owner})"
		direct := pending + audience + " AND recipient = '' AND mm_chat_wakes.session = {:s} AND mm_chat_wakes.explicit = true AND m.expires_at > {:now}"
		if !intake && !fallback && mode != omniRoutingLegacy {
			direct += " AND NOT (" + omniStampedPartsSQL("m.parts") + ")"
		}
		if intake {
			direct += " AND " + omniIntakeMemberFilter("m.author")
		}
		add(chat, direct)
		if person {
			filter := pending + audience + " AND recipient = {:owner} AND m.channel != {:channel} AND " + omniPersonWinnerSQL("mm_chat_messages", "m", "chat", "mm_chat_wakes.id", "{:owner}") + " = {:s}"
			if intake {
				filter += " AND " + omniIntakeMemberFilter("m.author")
			}
			add(chat, filter)
		}
		if !hidden && (mode == omniRoutingLegacy || fallback || intake && omniEligibleInboxSession(agent, now)) {
			if elected, err := omniInboxProjectFilter(s.app, agent, now, mode); err == nil && elected != nil {
				election := " AND " + elected("m.project", params)
				add(chat, pending+" AND m.expires_at > {:now} AND recipient = {:owner} AND m.channel = {:channel}"+election)
				add(chat, pending+audience+" AND m.expires_at > {:now} AND recipient = '' AND mm_chat_wakes.session = {:s} AND mm_chat_wakes.digest = true"+election)
				add(chat, pending+audience+" AND m.expires_at > {:now} AND recipient = '' AND mm_chat_wakes.explicit = false AND mm_chat_wakes.digest = false AND mm_chat_wakes.session IN (SELECT session_id FROM mm_agents WHERE owner = {:owner})"+election)
			}
		}
	}
	query := "SELECT " + strings.Join(clauses, " OR ")
	return func() bool {
		now := time.Now()
		params["now"] = omniDate(now)
		omniPersonPresenceParams(params, now)
		var found bool
		return s.app.DB().NewQuery(query).Bind(params).Row(&found) == nil && found
	}
}
