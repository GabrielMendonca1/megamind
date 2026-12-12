package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	setRequired := func(app core.App, required bool) error {
		c, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		c.Fields.GetByName("project").(*core.TextField).Required = required
		return app.Save(c)
	}
	m.Register(func(app core.App) error { return setRequired(app, false) }, func(app core.App) error {
		// Preserve presence history but ensure the old hub never treats these
		// projectless sessions as live after restoring the required field.
		if _, err := app.DB().NewQuery("UPDATE mm_agents SET closed = true WHERE project IS NULL OR project = ''").Execute(); err != nil {
			return err
		}
		return setRequired(app, true)
	})
}
