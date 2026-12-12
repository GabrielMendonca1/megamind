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
		c := core.NewBaseCollection("mm_app_telemetry_events")
		c.Fields.Add(
			&core.RelationField{Name: "device", CollectionId: devices.Id, MaxSelect: 1, Required: true, CascadeDelete: true},
			&core.RelationField{Name: "user", CollectionId: users.Id, MaxSelect: 1},
			&core.TextField{Name: "name", Required: true, Max: 64},
			&core.TextField{Name: "event_id", Max: 64},
			&core.DateField{Name: "ts"},
			&core.JSONField{Name: "props", MaxSize: 64 << 10},
			&core.TextField{Name: "app_version", Max: 200},
			&core.TextField{Name: "platform", Max: 200},
			&core.TextField{Name: "arch", Max: 200},
			&core.TextField{Name: "os_version", Max: 200},
			&core.TextField{Name: "channel", Max: 200},
			&core.TextField{Name: "install_id", Max: 200},
			&core.TextField{Name: "session_id", Max: 200},
			&core.AutodateField{Name: "created", OnCreate: true},
		)
		c.AddIndex("idx_mm_app_telemetry_created", false, "created", "")
		c.AddIndex("idx_mm_app_telemetry_name", false, "name, created", "")
		c.AddIndex("idx_mm_app_telemetry_event_id", true, "device, event_id", "event_id != ''")
		return app.Save(c)
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_app_telemetry_events")
		if err != nil {
			return err
		}
		return app.Delete(c)
	})
}
