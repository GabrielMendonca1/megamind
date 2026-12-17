package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Old mm clients repeat the launch Space on every hello. An explicit leave
// overrides that hint until another explicit join.
func init() {
	m.Register(func(app core.App) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		if agents.Fields.GetByName("space_detached") != nil {
			return nil
		}
		agents.Fields.Add(&core.BoolField{Name: "space_detached", Hidden: true})
		return app.Save(agents)
	}, func(app core.App) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		agents.Fields.RemoveByName("space_detached")
		return app.Save(agents)
	})
}
