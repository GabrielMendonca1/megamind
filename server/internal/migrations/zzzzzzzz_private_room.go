package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// A private room (the production smoke room) belongs to one user: only that
// user's sessions follow it and it survives a projects.json sync.
func init() {
	m.Register(func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_projects")
		if err != nil {
			return err
		}
		c.Fields.Add(&core.TextField{Name: "private_owner", Max: 15, Hidden: true})
		return app.Save(c)
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_projects")
		if err != nil {
			return err
		}
		c.Fields.RemoveByName("private_owner")
		return app.Save(c)
	})
}
