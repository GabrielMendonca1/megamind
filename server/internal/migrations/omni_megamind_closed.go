package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// v6 `bye` closes a session on purpose: it leaves `who` and the address
// resolution immediately instead of waiting for the one-hour presence window to
// run out. `hello` clears the flag when the same session id comes back. The v5
// tools (list_sessions, list_sessions, wakes) never read it, so sessions written
// before this field behave exactly as they did.
func init() {
	m.Register(func(app core.App) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		if agents.Fields.GetByName("closed") != nil {
			return nil
		}
		agents.Fields.Add(&core.BoolField{Name: "closed"})
		return app.Save(agents)
	}, func(app core.App) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		agents.Fields.RemoveByName("closed")
		return app.Save(agents)
	})
}
