package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_messages")
		if err != nil {
			return err
		}
		c.Fields.Add(&core.TextField{Name: "steer_mode", Max: 9, Hidden: true})
		c.Fields.Add(&core.TextField{Name: "steer_sender_device", Max: 15, Hidden: true})
		return app.Save(c)
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_messages")
		if err != nil {
			return err
		}
		c.Fields.RemoveByName("steer_mode")
		c.Fields.RemoveByName("steer_sender_device")
		return app.Save(c)
	})
}
