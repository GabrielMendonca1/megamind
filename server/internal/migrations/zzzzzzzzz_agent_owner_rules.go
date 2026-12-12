package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	const auth = `@request.auth.id != ""`
	setRules := func(app core.App, rule string) error {
		c, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		c.ListRule, c.ViewRule = &rule, &rule
		return app.Save(c)
	}
	m.Register(func(app core.App) error {
		// REST (including aliases and relation expansion) and record realtime
		// delivery share these rules. Writes stay locked to the hub's tools.
		return setRules(app, auth+` && @request.auth.collectionName = "users" && owner = @request.auth.id`)
	}, func(app core.App) error {
		return setRules(app, `(`+auth+`) && (hidden = false || owner = @request.auth.id)`)
	})
}
