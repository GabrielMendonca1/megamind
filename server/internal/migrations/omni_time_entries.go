package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		c := core.NewBaseCollection("mm_time_entries")
		rule := `@request.auth.id != ""`
		c.ListRule, c.ViewRule = &rule, &rule
		min, max := float64(0), float64(86400)
		c.Fields.Add(
			&core.RelationField{Name: "owner", CollectionId: users.Id, MaxSelect: 1, Required: true},
			&core.RelationField{Name: "device", CollectionId: devices.Id, MaxSelect: 1, Required: true},
			&core.TextField{Name: "owner_name", Max: 150},
			&core.TextField{Name: "project", Required: true, Max: 64, Pattern: `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`},
			&core.TextField{Name: "date", Required: true, Min: 10, Max: 10, Pattern: `^\d{4}-\d{2}-\d{2}$`},
			&core.NumberField{Name: "seconds", Min: &min, Max: &max},
			&core.AutodateField{Name: "created", OnCreate: true},
			&core.AutodateField{Name: "updated", OnCreate: true, OnUpdate: true},
		)
		c.AddIndex("idx_mm_time_identity", true, "owner, device, project, date", "")
		c.AddIndex("idx_mm_time_date", false, "date, project", "")
		return app.Save(c)
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_time_entries")
		if err != nil {
			return err
		}
		return app.Delete(c)
	})
}
