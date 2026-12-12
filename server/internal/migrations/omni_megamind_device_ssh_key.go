package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		if devices.Fields.GetByName("ssh_public_key") == nil {
			devices.Fields.Add(&core.TextField{Name: "ssh_public_key", Max: 1024})
		}
		return app.Save(devices)
	}, func(app core.App) error {
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		devices.Fields.RemoveByName("ssh_public_key")
		return app.Save(devices)
	})
}
