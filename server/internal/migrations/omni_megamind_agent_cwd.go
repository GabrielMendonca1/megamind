package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Optional presence metadata. Existing sessions keep an unknown transition
// instant: their last heartbeat is not necessarily their last state change.
func init() {
	m.Register(func(app core.App) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		if agents.Fields.GetByName("cwd") == nil {
			agents.Fields.Add(&core.TextField{Name: "cwd", Max: 512})
		}
		if agents.Fields.GetByName("status_since") == nil {
			agents.Fields.Add(&core.DateField{Name: "status_since"})
		}
		return app.Save(agents)
	}, func(app core.App) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		agents.Fields.RemoveByName("cwd")
		agents.Fields.RemoveByName("status_since")
		return app.Save(agents)
	})
}
