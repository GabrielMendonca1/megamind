package migrations

import (
	"slices"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// The Omni desktop app registers a presence session of its own ("app online"),
// but runs no agent: it gets its own harness so the chat never wakes it as if
// it were a Pi/Claude Code/Codex session.
func init() {
	const harness = "desktop"
	setValues := func(app core.App, values []string) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		field, ok := agents.Fields.GetByName("harness").(*core.SelectField)
		if !ok {
			return nil
		}
		field.Values = values
		return app.Save(agents)
	}
	m.Register(func(app core.App) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		field, ok := agents.Fields.GetByName("harness").(*core.SelectField)
		if !ok || slices.Contains(field.Values, harness) {
			return nil
		}
		return setValues(app, append(slices.Clone(field.Values), harness))
	}, func(app core.App) error {
		return setValues(app, []string{"pi", "claude-code", "codex"})
	})
}
