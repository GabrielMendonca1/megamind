package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	// Presence v2: last authenticated device MCP use, written at most once per
	// minute per device. Optional; existing devices keep an empty value.
	m.Register(func(app core.App) error {
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		if devices.Fields.GetByName("last_used_at") != nil {
			return nil
		}
		devices.Fields.Add(&core.DateField{Name: "last_used_at"})
		return app.Save(devices)
	}, func(app core.App) error {
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		devices.Fields.RemoveByName("last_used_at")
		return app.Save(devices)
	})
}
