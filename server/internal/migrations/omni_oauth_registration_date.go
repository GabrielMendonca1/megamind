package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		clients, err := app.FindCollectionByNameOrId("mm_oauth_clients")
		if err != nil {
			return err
		}
		// The previous last_used_at is mutable, not a registration date.
		clients.Fields.Add(&core.DateField{Name: "registered_at"})
		return app.Save(clients)
	}, func(app core.App) error {
		clients, err := app.FindCollectionByNameOrId("mm_oauth_clients")
		if err != nil {
			return err
		}
		clients.Fields.RemoveByName("registered_at")
		return app.Save(clients)
	})
}
