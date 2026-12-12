package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_device_commands")
		if err != nil {
			return err
		}
		c.Fields.Add(&core.TextField{Name: "request_id", Max: 36, Hidden: true}, &core.TextField{Name: "requester_device", Max: 15, Hidden: true})
		c.AddIndex("idx_mm_open_request_id", true, "actor, requester_device, request_id", "request_id != ''")
		return app.Save(c)
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_device_commands")
		if err != nil {
			return err
		}
		c.RemoveIndex("idx_mm_open_request_id")
		c.Fields.RemoveByName("requester_device")
		c.Fields.RemoveByName("request_id")
		return app.Save(c)
	})
}
