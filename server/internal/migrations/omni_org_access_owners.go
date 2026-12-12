package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Owner-role freshness for the SSH owners export, kept apart from synced_at /
// error so a repo collaborator failure does not block owner keys. Additive and
// idempotent; existing rows stay empty until the next org sync.
func init() {
	m.Register(func(app core.App) error {
		access, err := app.FindCollectionByNameOrId("mm_org_access")
		if err != nil {
			return err
		}
		changed := false
		if access.Fields.GetByName("owners_synced_at") == nil {
			access.Fields.Add(&core.DateField{Name: "owners_synced_at"})
			changed = true
		}
		if access.Fields.GetByName("owners_error") == nil {
			access.Fields.Add(&core.TextField{Name: "owners_error"})
			changed = true
		}
		if !changed {
			return nil
		}
		return app.Save(access)
	}, func(app core.App) error {
		access, err := app.FindCollectionByNameOrId("mm_org_access")
		if err != nil {
			return err
		}
		access.Fields.RemoveByName("owners_synced_at")
		access.Fields.RemoveByName("owners_error")
		return app.Save(access)
	})
}
