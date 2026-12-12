package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(omniAgentClientSchema, nil)
}

// mm_agents.client records the runtime/version a session registered with, e.g. "agent/v0.6.9".
// Max fits a 32-char runtime, "/" and a 200-char release tag.
func omniAgentClientSchema(app core.App) error {
	a, err := app.FindCollectionByNameOrId("mm_agents")
	if err != nil {
		return err
	}
	if a.Fields.GetByName("client") != nil {
		return nil
	}
	a.Fields.Add(&core.TextField{Name: "client", Max: 240})
	return app.Save(a)
}
