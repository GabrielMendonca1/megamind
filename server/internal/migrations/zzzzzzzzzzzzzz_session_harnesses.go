package migrations

import (
	"slices"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	update := func(app core.App, add bool) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		field := agents.Fields.GetByName("harness").(*core.SelectField)
		values := slices.DeleteFunc(slices.Clone(field.Values), func(h string) bool { return h == "gemini" || h == "antigravity" })
		if add {
			values = append(values, "gemini", "antigravity")
		}
		field.Values = values
		return app.Save(agents)
	}
	m.Register(func(app core.App) error { return update(app, true) }, func(app core.App) error { return update(app, false) })
}
