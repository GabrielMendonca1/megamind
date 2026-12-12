package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	// Upgrade installations that already ran omni_devices.go. Do not restore
	// cascading deletion on rollback: losing a reservation is irreversible.
	m.Register(func(app core.App) error {
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		owner := devices.Fields.GetByName("owner").(*core.RelationField)
		owner.Required = false
		owner.CascadeDelete = false
		return app.Save(devices)
	}, nil)
}
