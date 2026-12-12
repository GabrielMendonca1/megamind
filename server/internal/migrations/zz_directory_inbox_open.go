package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		c.Fields.Add(&core.JSONField{Name: "desktop_features", MaxSize: 2304, Hidden: true}, &core.TextField{Name: "directory_spawn_target", Max: 72, Hidden: true})
		c.Fields.GetByName("project").(*core.TextField).Pattern = `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`
		return app.Save(c)
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		c.Fields.RemoveByName("desktop_features")
		c.Fields.RemoveByName("directory_spawn_target")
		c.Fields.GetByName("project").(*core.TextField).Pattern = `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`
		return app.Save(c)
	})
}
