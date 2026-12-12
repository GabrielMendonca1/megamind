package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	change := func(app core.App, up bool) error {
		c, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		if up {
			c.Fields.Add(&core.BoolField{Name: "inbox_capable"})
		} else {
			c.Fields.RemoveByName("inbox_capable")
		}
		return app.Save(c)
	}
	m.Register(func(app core.App) error { return change(app, true) }, func(app core.App) error { return change(app, false) })
}
