package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// A session can publish a short preview of the prompt its human last typed, so
// the other partners see what it is working on without asking. Both fields are
// optional: sessions registered before them, and clients that never send a
// prompt, read empty — exactly the behaviour they had.
func init() {
	m.Register(func(app core.App) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		if agents.Fields.GetByName("last_prompt") != nil {
			return nil
		}
		// 140 runes: a preview, truncated by the client and again by the server.
		agents.Fields.Add(
			&core.TextField{Name: "last_prompt", Max: 140},
			&core.DateField{Name: "last_prompt_at"},
		)
		return app.Save(agents)
	}, func(app core.App) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		agents.Fields.RemoveByName("last_prompt")
		agents.Fields.RemoveByName("last_prompt_at")
		return app.Save(agents)
	})
}
