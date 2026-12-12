package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		wakes, err := app.FindCollectionByNameOrId("mm_chat_wakes")
		if err != nil {
			return err
		}
		if wakes.Fields.GetByName("explicit") != nil {
			return nil
		}
		wakes.Fields.Add(&core.BoolField{Name: "explicit"})
		return app.Save(wakes)
	}, func(app core.App) error {
		wakes, err := app.FindCollectionByNameOrId("mm_chat_wakes")
		if err != nil {
			return err
		}
		wakes.Fields.RemoveByName("explicit")
		return app.Save(wakes)
	})
}
