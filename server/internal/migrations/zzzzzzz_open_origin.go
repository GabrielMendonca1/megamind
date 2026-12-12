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
		c.Fields.Add(&core.TextField{Name: "origin_session_id", Max: 36, Hidden: true})
		return app.Save(c)
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_device_commands")
		if err != nil {
			return err
		}
		c.Fields.RemoveByName("origin_session_id")
		return app.Save(c)
	})
}
