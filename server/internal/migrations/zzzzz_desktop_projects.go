package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// desktop_projects: the project ids a live desktop presence maps to local
// folders (directory contract §8). Ids only; folders stay on the device.
func init() {
	m.Register(func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		c.Fields.Add(&core.JSONField{Name: "desktop_projects", MaxSize: 20480, Hidden: true})
		return app.Save(c)
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		c.Fields.RemoveByName("desktop_projects")
		return app.Save(c)
	})
}
