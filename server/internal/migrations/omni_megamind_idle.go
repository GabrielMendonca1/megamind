package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// An agent session can be open but not working: the Pi is at the prompt waiting
// for its human. It stays wakeable (so it still counts as "online" in the chat)
// but it is not competing for files, so it is kept out of the overlap warning.
// Sessions registered before this field, and clients that never send it, are
// false — exactly the behaviour they had.
func init() {
	m.Register(func(app core.App) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		if agents.Fields.GetByName("idle") != nil {
			return nil
		}
		agents.Fields.Add(&core.BoolField{Name: "idle"})
		return app.Save(agents)
	}, func(app core.App) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		agents.Fields.RemoveByName("idle")
		return app.Save(agents)
	})
}
