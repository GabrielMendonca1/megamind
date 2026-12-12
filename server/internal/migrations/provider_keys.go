package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		if _, err := app.FindCollectionByNameOrId("provider_keys"); err == nil {
			return nil
		}
		adminOnly := "@request.auth.role = 'admin'"
		collection := core.NewBaseCollection("provider_keys")
		collection.ListRule = &adminOnly
		collection.ViewRule = &adminOnly
		collection.CreateRule = &adminOnly
		collection.UpdateRule = &adminOnly
		collection.DeleteRule = &adminOnly
		collection.Fields.Add(&core.TextField{Name: "provider", Required: true})
		collection.Fields.Add(&core.TextField{Name: "token"})
		collection.Fields.Add(&core.TextField{Name: "extra"})
		collection.AddIndex("idx_provider_keys_provider", true, "provider", "")
		return app.Save(collection)
	}, nil)
}
