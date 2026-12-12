package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Project context: STATUS.md / AGENTS.md read from the first GitHub repo of each
// project (internal/hub/omni_project_context.go). The files are the single source
// of truth for open tasks; the Mainframe only mirrors them read-only. Access rules
// of mm_projects stay untouched (locked writes, authenticated reads).
func init() {
	const contextSize = 256 << 10

	m.Register(func(app core.App) error {
		projects, err := app.FindCollectionByNameOrId("mm_projects")
		if err != nil {
			return err
		}
		if projects.Fields.GetByName("status_md") != nil {
			return nil
		}
		projects.Fields.Add(
			&core.TextField{Name: "status_md", Max: contextSize},
			&core.TextField{Name: "agents_md", Max: contextSize},
			// Repo the context was read from (`host/owner/name`), for the UI link.
			&core.TextField{Name: "context_repo", Max: 200},
			&core.DateField{Name: "context_synced_at"},
			// Short human reason of the last failed fetch; never carries a token.
			&core.TextField{Name: "context_error", Max: 200},
		)
		return app.Save(projects)
	}, func(app core.App) error {
		projects, err := app.FindCollectionByNameOrId("mm_projects")
		if err != nil {
			return err
		}
		for _, name := range []string{"status_md", "agents_md", "context_repo", "context_synced_at", "context_error"} {
			projects.Fields.RemoveByName(name)
		}
		return app.Save(projects)
	})
}
