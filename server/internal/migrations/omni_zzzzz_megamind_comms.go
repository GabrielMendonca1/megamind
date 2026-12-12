package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	fields := map[string][]core.Field{
		"mm_agents":     {&core.DateField{Name: "last_input_at"}, &core.BoolField{Name: "inbox_pin"}, &core.DateField{Name: "inbox_pinned_at"}},
		"mm_messages":   {&core.DateField{Name: "notified_at"}, &core.DateField{Name: "handled_at"}, &core.TextField{Name: "handled_by_session", Max: 36}},
		"mm_requests":   {&core.DateField{Name: "notified_at"}, &core.DateField{Name: "handled_at"}, &core.TextField{Name: "inbox_handled_by_session", Max: 36}},
		"mm_chat_wakes": {&core.DateField{Name: "notified_at"}, &core.DateField{Name: "handled_at"}, &core.TextField{Name: "handled_by_session", Max: 36}, &core.TextField{Name: "recipient", Max: 15}},
	}
	change := func(app core.App, up bool) error {
		for _, name := range []string{"mm_agents", "mm_messages", "mm_requests", "mm_chat_wakes"} {
			c, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			for _, field := range fields[name] {
				if up {
					if c.Fields.GetByName(field.GetName()) == nil {
						c.Fields.Add(field)
					}
				} else {
					c.Fields.RemoveByName(field.GetName())
				}
			}
			if name == "mm_chat_wakes" {
				c.Fields.GetByName("session").(*core.TextField).Required = !up
				if up {
					c.AddIndex("idx_mm_chat_wakes_recipient", false, "recipient, acked_at, created", "")
				} else {
					c.RemoveIndex("idx_mm_chat_wakes_recipient")
				}
			}
			if err := app.Save(c); err != nil {
				return err
			}
		}
		query := `CREATE TABLE IF NOT EXISTS mm_inbox_notified (
            desktop_session TEXT NOT NULL, collection TEXT NOT NULL, item TEXT NOT NULL,
            notified_at TEXT NOT NULL, handled_offered INTEGER NOT NULL DEFAULT 0, cleared_at TEXT NOT NULL DEFAULT '',
            PRIMARY KEY (desktop_session, collection, item)
        ) WITHOUT ROWID`
		if !up {
			query = "DROP TABLE IF EXISTS mm_inbox_notified"
		}
		_, err := app.DB().NewQuery(query).Execute()
		return err
	}
	m.Register(func(app core.App) error { return change(app, true) }, func(app core.App) error { return change(app, false) })
}
