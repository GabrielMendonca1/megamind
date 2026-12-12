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
		devices := core.NewBaseCollection("mm_devices")
		devices.Fields.Add(
			// Retain ownerless devices as permanent credential-hash reservations.
			// Owner deletion clears this relation; it must not delete the device.
			&core.RelationField{Name: "owner", CollectionId: users.Id, MaxSelect: 1},
			&core.TextField{Name: "label", Required: true, Max: 80},
			&core.TextField{Name: "credential_hash", Required: true, Pattern: `^[a-f0-9]{64}$`},
			&core.DateField{Name: "created_at", Required: true},
			&core.DateField{Name: "expires_at", Required: true},
			&core.DateField{Name: "revoked_at"},
		)
		devices.AddIndex("idx_mm_devices_credential", true, "credential_hash", "")
		if err := app.Save(devices); err != nil {
			return err
		}
		enrollments := core.NewBaseCollection("mm_device_enrollments")
		enrollments.Fields.Add(
			&core.TextField{Name: "credential_hash", Required: true, Pattern: `^[a-f0-9]{64}$`},
			&core.TextField{Name: "code_hash", Required: true, Pattern: `^[a-f0-9]{64}$`},
			&core.TextField{Name: "label", Required: true, Max: 80},
			&core.SelectField{Name: "status", Required: true, MaxSelect: 1, Values: []string{"pending", "approved", "denied", "expired"}},
			&core.DateField{Name: "expires_at", Required: true},
			&core.DateField{Name: "retain_until", Required: true},
			&core.RelationField{Name: "approving_user", CollectionId: users.Id, MaxSelect: 1},
			&core.RelationField{Name: "device", CollectionId: devices.Id, MaxSelect: 1},
		)
		enrollments.AddIndex("idx_mm_enrollment_credential", true, "credential_hash", "")
		enrollments.AddIndex("idx_mm_enrollment_code", true, "code_hash", "")
		// All API rules remain nil (locked); only server handlers access these records.
		return app.Save(enrollments)
	}, func(app core.App) error {
		for _, name := range []string{"mm_device_enrollments", "mm_devices"} {
			c, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			if err := app.Delete(c); err != nil {
				return err
			}
		}
		return nil
	})
}
