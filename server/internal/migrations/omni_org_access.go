package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		users.Fields.Add(&core.TextField{Name: "github_login", Pattern: "^[A-Za-z0-9-]{1,39}$"})
		if users.UpdateRule != nil {
			rule := "(" + *users.UpdateRule + ") && (@request.body.github_login:changed = false || @request.auth.role = 'admin')"
			users.UpdateRule = &rule
		}
		if users.CreateRule != nil {
			rule := "(" + *users.CreateRule + ") && (@request.body.github_login:isset = false || @request.auth.role = 'admin')"
			users.CreateRule = &rule
		}
		if err := app.Save(users); err != nil {
			return err
		}
		access := core.NewBaseCollection("mm_org_access")
		rule := "@request.auth.role = 'admin'"
		access.ListRule, access.ViewRule = &rule, &rule
		access.Fields.Add(
			&core.RelationField{Name: "user", CollectionId: users.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.TextField{Name: "github_login"},
			&core.SelectField{Name: "org_role", Values: []string{"owner", "member", "none", "unknown"}, MaxSelect: 1},
			&core.JSONField{Name: "repos"},
			&core.DateField{Name: "synced_at"},
			&core.TextField{Name: "error"},
		)
		access.AddIndex("idx_mm_org_access_user", true, "user", "")
		if err := app.Save(access); err != nil {
			return err
		}
		approvals, err := app.FindCollectionByNameOrId("mm_approvals")
		if err != nil {
			return err
		}
		approvals.Fields.Add(&core.SelectField{Name: "authority", Values: []string{"self", "required", "unknown"}, MaxSelect: 1})
		return app.Save(approvals)
	}, nil)
}
