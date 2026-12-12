package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Omni Megamind collections. Every collection is written exclusively by the Go
// handlers in internal/hub (omni_store.go / omni_projects.go): Create/Update/
// Delete rules stay nil (locked). Collections the web UI reads expose
// List/View to any authenticated PB user; conversations (mm_messages) stay
// completely invisible to the web API.
func init() {
	const auth = "@request.auth.id != \"\""
	const uuidPattern = `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	const keyPattern = `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`

	m.Register(func(app core.App) error {
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		timestamps := func(c *core.Collection) {
			c.Fields.Add(
				&core.AutodateField{Name: "created", OnCreate: true},
				&core.AutodateField{Name: "updated", OnCreate: true, OnUpdate: true},
			)
		}
		readable := func(c *core.Collection) {
			rule := auth
			c.ListRule = &rule
			c.ViewRule = &rule
		}

		// Imported from projects.json (repo omni-tech-ltda/omni); never edited here.
		projects := core.NewBaseCollection("mm_projects")
		projects.Fields.Add(
			&core.TextField{Name: "key", Required: true, Max: 64, Pattern: keyPattern},
			&core.TextField{Name: "title", Required: true, Max: 200},
			&core.SelectField{Name: "status", Required: true, MaxSelect: 1, Values: []string{"active", "paused", "archived"}},
			&core.JSONField{Name: "repos", MaxSize: 8 << 10},
			&core.DateField{Name: "synced_at", Required: true},
		)
		timestamps(projects)
		readable(projects)
		projects.AddIndex("idx_mm_projects_key", true, "key", "")
		if err := app.Save(projects); err != nil {
			return err
		}

		// Presence: one record per agent session. Visible to every partner.
		agents := core.NewBaseCollection("mm_agents")
		agents.Fields.Add(
			&core.TextField{Name: "session_id", Required: true, Max: 36, Pattern: uuidPattern},
			&core.RelationField{Name: "device", CollectionId: devices.Id, MaxSelect: 1, Required: true},
			&core.RelationField{Name: "owner", CollectionId: users.Id, MaxSelect: 1},
			// Denormalised: the users collection is not readable by other users.
			&core.TextField{Name: "owner_name", Max: 150},
			&core.TextField{Name: "device_label", Max: 80},
			&core.TextField{Name: "project", Required: true, Max: 64, Pattern: keyPattern},
			&core.SelectField{Name: "harness", Required: true, MaxSelect: 1, Values: []string{"pi", "claude-code", "codex"}},
			&core.TextField{Name: "label", Required: true, Max: 80},
			&core.TextField{Name: "note", Max: 120},
			&core.TextField{Name: "branch", Max: 120},
			&core.JSONField{Name: "paths", MaxSize: 32 << 10},
			&core.DateField{Name: "registered_at", Required: true},
			&core.DateField{Name: "last_seen", Required: true},
		)
		timestamps(agents)
		readable(agents)
		agents.AddIndex("idx_mm_agents_session", true, "session_id", "")
		agents.AddIndex("idx_mm_agents_project", false, "project, last_seen", "")
		if err := app.Save(agents); err != nil {
			return err
		}

		// Peer-to-peer work requests. Bodies are visible to the partners in the web.
		requests := core.NewBaseCollection("mm_requests")
		requests.Fields.Add(
			&core.TextField{Name: "from_session", Required: true, Max: 36, Pattern: uuidPattern},
			&core.RelationField{Name: "from_device", CollectionId: devices.Id, MaxSelect: 1},
			&core.RelationField{Name: "from_owner", CollectionId: users.Id, MaxSelect: 1},
			&core.TextField{Name: "from_owner_name", Max: 150},
			&core.TextField{Name: "from_label", Max: 80},
			&core.SelectField{Name: "to_kind", Required: true, MaxSelect: 1, Values: []string{"session", "device", "actor"}},
			&core.TextField{Name: "to_value", Required: true, Max: 64},
			&core.TextField{Name: "project", Max: 64},
			&core.TextField{Name: "title", Required: true, Max: 200},
			&core.TextField{Name: "body", Required: true, Max: 8 << 10},
			&core.SelectField{Name: "status", Required: true, MaxSelect: 1, Values: []string{"sent", "accepted", "declined", "in_progress", "done", "failed", "expired"}},
			&core.TextField{Name: "result", Max: 8 << 10},
			&core.TextField{Name: "handled_by_session", Max: 36},
			&core.TextField{Name: "request_id", Required: true, Max: 36, Pattern: uuidPattern},
			&core.DateField{Name: "expires_at", Required: true},
			&core.DateField{Name: "updated_at", Required: true},
			// Delivery bookkeeping for the agent inbox (never a status change).
			&core.DateField{Name: "delivered_at"},
			&core.DateField{Name: "acked_at"},
			// Last status already delivered to the requesting session.
			&core.TextField{Name: "notified_status", Max: 16},
		)
		timestamps(requests)
		readable(requests)
		requests.AddIndex("idx_mm_requests_idem", true, "from_session, request_id", "")
		requests.AddIndex("idx_mm_requests_to", false, "to_kind, to_value, status", "")
		if err := app.Save(requests); err != nil {
			return err
		}

		// Human approval gate. Only PB users (role user/admin) decide.
		approvals := core.NewBaseCollection("mm_approvals")
		approvals.Fields.Add(
			&core.RelationField{Name: "request", CollectionId: requests.Id, MaxSelect: 1},
			&core.TextField{Name: "session", Required: true, Max: 36, Pattern: uuidPattern},
			&core.RelationField{Name: "device", CollectionId: devices.Id, MaxSelect: 1},
			&core.RelationField{Name: "owner", CollectionId: users.Id, MaxSelect: 1},
			&core.TextField{Name: "owner_name", Max: 150},
			&core.TextField{Name: "project", Max: 64},
			&core.SelectField{Name: "action", Required: true, MaxSelect: 1, Values: []string{"push", "pr", "merge", "deploy", "production", "destructive", "third_party", "other"}},
			&core.TextField{Name: "summary", Required: true, Max: 500},
			&core.TextField{Name: "detail", Max: 4 << 10},
			&core.SelectField{Name: "status", Required: true, MaxSelect: 1, Values: []string{"pending", "approved", "denied", "expired"}},
			&core.RelationField{Name: "decided_by", CollectionId: users.Id, MaxSelect: 1},
			&core.TextField{Name: "decided_by_name", Max: 150},
			&core.DateField{Name: "decided_at"},
			&core.TextField{Name: "note", Max: 500},
			&core.DateField{Name: "expires_at", Required: true},
			&core.TextField{Name: "request_id", Required: true, Max: 36, Pattern: uuidPattern},
			// Last decision status already delivered to the requesting session.
			&core.TextField{Name: "notified_status", Max: 16},
		)
		timestamps(approvals)
		readable(approvals)
		approvals.AddIndex("idx_mm_approvals_idem", true, "session, request_id", "")
		approvals.AddIndex("idx_mm_approvals_pending", false, "status, expires_at", "")
		if err := app.Save(approvals); err != nil {
			return err
		}

		// Agent-to-agent conversations: never exposed by the PB API (rules nil).
		messages := core.NewBaseCollection("mm_messages")
		messages.Fields.Add(
			&core.TextField{Name: "from_session", Required: true, Max: 36, Pattern: uuidPattern},
			&core.RelationField{Name: "from_device", CollectionId: devices.Id, MaxSelect: 1},
			&core.RelationField{Name: "from_owner", CollectionId: users.Id, MaxSelect: 1},
			&core.TextField{Name: "from_owner_name", Max: 150},
			&core.TextField{Name: "from_label", Max: 80},
			&core.SelectField{Name: "to_kind", Required: true, MaxSelect: 1, Values: []string{"session", "device", "actor"}},
			&core.TextField{Name: "to_value", Required: true, Max: 64},
			&core.TextField{Name: "project", Max: 64},
			&core.TextField{Name: "body", Required: true, Max: 8 << 10},
			&core.TextField{Name: "request_id", Required: true, Max: 36, Pattern: uuidPattern},
			&core.RelationField{Name: "reply_to", CollectionId: requests.Id, MaxSelect: 1},
			&core.DateField{Name: "expires_at", Required: true},
			&core.DateField{Name: "delivered_at"},
			&core.DateField{Name: "acked_at"},
		)
		timestamps(messages)
		messages.AddIndex("idx_mm_messages_idem", true, "from_session, request_id", "")
		messages.AddIndex("idx_mm_messages_to", false, "to_kind, to_value, acked_at", "")
		if err := app.Save(messages); err != nil {
			return err
		}

		handoffs := core.NewBaseCollection("mm_handoffs")
		handoffs.Fields.Add(
			&core.TextField{Name: "session", Required: true, Max: 36, Pattern: uuidPattern},
			&core.RelationField{Name: "device", CollectionId: devices.Id, MaxSelect: 1},
			&core.RelationField{Name: "owner", CollectionId: users.Id, MaxSelect: 1},
			&core.TextField{Name: "owner_name", Max: 150},
			&core.TextField{Name: "project", Max: 64},
			&core.TextField{Name: "branch", Max: 120},
			&core.JSONField{Name: "paths", MaxSize: 32 << 10},
			&core.TextField{Name: "summary", Required: true, Max: 8 << 10},
			&core.DateField{Name: "created_at", Required: true},
		)
		timestamps(handoffs)
		readable(handoffs)
		handoffs.AddIndex("idx_mm_handoffs_project", false, "project, created_at", "")
		return app.Save(handoffs)
	}, func(app core.App) error {
		for _, name := range []string{"mm_handoffs", "mm_messages", "mm_approvals", "mm_requests", "mm_agents", "mm_projects"} {
			c, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			if err := app.Delete(c); err != nil {
				return err
			}
		}
		return nil
	})
}
