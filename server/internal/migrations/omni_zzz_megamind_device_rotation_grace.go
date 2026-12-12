package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Credential rotation grace: the replaced bearer hash may repeat the same
// rotation until previous_valid_until. rotation_nonce lets the hub re-derive
// the issued credential from the old bearer without storing the credential.
// Additive and idempotent; existing devices keep empty values.
func init() {
	m.Register(func(app core.App) error {
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		if devices.Fields.GetByName("previous_credential_hash") == nil {
			devices.Fields.Add(&core.TextField{Name: "previous_credential_hash", Pattern: `^[a-f0-9]{64}$`, Hidden: true})
		}
		if devices.Fields.GetByName("previous_valid_until") == nil {
			devices.Fields.Add(&core.DateField{Name: "previous_valid_until"})
		}
		if devices.Fields.GetByName("rotation_nonce") == nil {
			devices.Fields.Add(&core.TextField{Name: "rotation_nonce", Pattern: `^[A-Za-z0-9_-]{43}$`, Hidden: true})
		}
		devices.AddIndex("idx_mm_devices_previous_credential", false, "previous_credential_hash", "previous_credential_hash != ''")
		return app.Save(devices)
	}, func(app core.App) error {
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		devices.RemoveIndex("idx_mm_devices_previous_credential")
		devices.Fields.RemoveByName("previous_credential_hash")
		devices.Fields.RemoveByName("previous_valid_until")
		devices.Fields.RemoveByName("rotation_nonce")
		return app.Save(devices)
	})
}
