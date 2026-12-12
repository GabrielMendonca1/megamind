package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	change := func(app core.App, up bool) error {
		for _, table := range []string{"mm_agents", "mm_messages", "mm_requests", "mm_chat_messages", "mm_chat_wakes"} {
			c, err := app.FindCollectionByNameOrId(table)
			if err != nil {
				return err
			}
			switch table {
			case "mm_agents":
				if up {
					c.Fields.Add(&core.BoolField{Name: "desktop_ack_notifies"})
					c.AddIndex("idx_mm_agents_owner_presence", false, "owner, closed, last_seen DESC, id", "")
				} else {
					c.Fields.RemoveByName("desktop_ack_notifies")
					c.RemoveIndex("idx_mm_agents_owner_presence")
				}
			case "mm_chat_messages":
				if up {
					c.Fields.Add(&core.JSONField{Name: "digest_woken", MaxSize: 16 << 10, Hidden: true})
				} else {
					c.Fields.RemoveByName("digest_woken")
				}
			case "mm_chat_wakes":
				if up {
					c.Fields.Add(&core.BoolField{Name: "digest"})
					c.AddIndex("idx_mm_chat_wakes_one_digest", true, "session", "digest = true AND acked_at = ''")
				} else {
					c.RemoveIndex("idx_mm_chat_wakes_one_digest")
					c.Fields.RemoveByName("digest")
				}
			default:
				predicate := "acked_at = ''"
				if table == "mm_requests" {
					predicate += " AND status = 'sent'"
				}
				for _, address := range []string{"actor", "session", "device"} {
					name := "idx_" + table + "_pending_" + address
					if up {
						c.AddIndex(name, false, "to_value, created", predicate+" AND to_kind = '"+address+"'")
					} else {
						c.RemoveIndex(name)
					}
				}
			}
			if err := app.Save(c); err != nil {
				return err
			}
		}
		return nil
	}
	m.Register(func(app core.App) error { return change(app, true) }, func(app core.App) error { return change(app, false) })
}
