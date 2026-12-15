package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Space sessions v1: the Space a session was explicitly linked to (fixed for
// the session's life) and its last published goal/task snapshot. Additive and
// idempotent; nothing is inferred from project or branch.
func init() {
	m.Register(func(app core.App) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		spaces, err := app.FindCollectionByNameOrId("mm_spaces")
		if err != nil {
			return err
		}
		changed := false
		if agents.Fields.GetByName("space") == nil {
			agents.Fields.Add(&core.RelationField{Name: "space", CollectionId: spaces.Id, MaxSelect: 1})
			changed = true
		}
		if agents.Fields.GetByName("work") == nil {
			agents.Fields.Add(&core.JSONField{Name: "work", MaxSize: 8 << 10})
			changed = true
		}
		if !changed {
			return nil
		}
		agents.AddIndex("idx_mm_agents_space", false, "space", "space != ''")
		return app.Save(agents)
	}, func(app core.App) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		agents.RemoveIndex("idx_mm_agents_space")
		agents.Fields.RemoveByName("space")
		agents.Fields.RemoveByName("work")
		return app.Save(agents)
	})
}
