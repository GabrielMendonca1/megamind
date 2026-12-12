package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	change := func(app core.App, up bool) error {
		for _, name := range []string{"mm_messages", "mm_requests"} {
			c, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			if up {
				if c.Fields.GetByName("attachments") == nil {
					c.Fields.Add(&core.FileField{Name: "attachments", MaxSelect: 10, MaxSize: 25 << 20, Protected: true}, &core.JSONField{Name: "attachments_meta", MaxSize: 16 << 10})
				}
				if name == "mm_messages" && c.Fields.GetByName("to_owner") == nil {
					c.Fields.Add(&core.TextField{Name: "to_owner", Max: 15})
				}
			} else {
				c.Fields.RemoveByName("attachments")
				c.Fields.RemoveByName("attachments_meta")
				if name == "mm_messages" {
					c.Fields.RemoveByName("to_owner")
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
