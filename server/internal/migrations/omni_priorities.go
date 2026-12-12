package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		projects, err := app.FindCollectionByNameOrId("mm_projects")
		if err != nil {
			return err
		}
		projects.Fields.Add(&core.JSONField{Name: "priority_state", MaxSize: 2 << 20})
		if err = app.Save(projects); err != nil {
			return err
		}
		c := core.NewBaseCollection("mm_priority_events")
		rule := `@request.auth.id != ""`
		c.ListRule, c.ViewRule = &rule, &rule
		c.Fields.Add(
			&core.TextField{Name: "project", Required: true, Max: 64},
			&core.SelectField{Name: "kind", Required: true, MaxSelect: 1, Values: []string{"started", "completed", "changed", "blocked", "unblocked"}},
			&core.JSONField{Name: "title", MaxSize: 2 << 20},
			&core.JSONField{Name: "percent"},
			&core.NumberField{Name: "done"}, &core.NumberField{Name: "total"},
			&core.JSONField{Name: "blocked_by", MaxSize: 2 << 20},
			&core.JSONField{Name: "previous_title", MaxSize: 2 << 20},
			&core.NumberField{Name: "duration_seconds"},
			&core.DateField{Name: "at", Required: true},
			&core.AutodateField{Name: "created", OnCreate: true},
			&core.AutodateField{Name: "updated", OnCreate: true, OnUpdate: true},
		)
		c.AddIndex("idx_mm_priority_project_at", false, "project, at", "")
		return app.Save(c)
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_priority_events")
		if err != nil {
			return err
		}
		if err = app.Delete(c); err != nil {
			return err
		}
		p, err := app.FindCollectionByNameOrId("mm_projects")
		if err != nil {
			return err
		}
		p.Fields.RemoveByName("priority_state")
		return app.Save(p)
	})
}
