package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		approvals, err := app.FindCollectionByNameOrId("mm_approvals")
		if err != nil {
			return err
		}
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		if approvals.Fields.GetByName("approver") == nil {
			approvals.Fields.Add(&core.RelationField{Name: "approver", CollectionId: users.Id, MaxSelect: 1})
		}
		if approvals.Fields.GetByName("decision_kind") == nil {
			approvals.Fields.Add(&core.SelectField{Name: "decision_kind", Values: []string{"self", "override"}, MaxSelect: 1})
		}
		return app.Save(approvals)
	}, func(app core.App) error {
		approvals, err := app.FindCollectionByNameOrId("mm_approvals")
		if err != nil {
			return err
		}
		approvals.Fields.RemoveByName("approver")
		approvals.Fields.RemoveByName("decision_kind")
		return app.Save(approvals)
	})
}
