package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// The one message model: items (anything said or asked, with its state),
// receipts (per-person delivery and read state) and events (the only feed).
func init() {
	m.Register(func(app core.App) error {
		return CreateItems(app)
	}, nil)
}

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
		items.AddIndex("idx_items_to_session", false, "to_session, created", "to_session != ''")
		items.AddIndex("idx_items_to_person", false, "to_person, created", "to_person != ''")
		items.AddIndex("idx_items_to_device", false, "to_device, created", "to_device != ''")
		items.AddIndex("idx_items_place", false, "place, created", "place != ''")
		items.AddIndex("idx_items_from_session", false, "from_session, created", "")
		items.AddIndex("idx_items_from_person", false, "from_person, created", "")
		items.AddIndex("idx_items_reply", false, "reply_to", "reply_to != ''")
		items.AddIndex("idx_items_kind_project", false, "kind, project, created", "")
		items.AddIndex("idx_items_state", false, "state, expires_at", "state != ''")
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
