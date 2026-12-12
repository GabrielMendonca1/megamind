package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// One database per company. API rules stay locked: membership is checked
// inside the person routes, never inferred from a caller-supplied owner.
func init() {
	m.Register(func(app core.App) error {
		projects, err := app.FindCollectionByNameOrId("mm_projects")
		if err != nil {
			return err
		}
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		spaces := core.NewBaseCollection("mm_spaces")
		spaces.Fields.Add(&core.RelationField{Name: "project", CollectionId: projects.Id, Required: true, MaxSelect: 1, CascadeDelete: true}, &core.TextField{Name: "name", Required: true, Max: 100}, &core.TextField{Name: "branch", Required: true, Max: 255}, &core.RelationField{Name: "owner", CollectionId: users.Id, Required: true, MaxSelect: 1, CascadeDelete: true}, &core.RelationField{Name: "members", CollectionId: users.Id, MaxSelect: 9999}, &core.AutodateField{Name: "created", OnCreate: true})
		if err := app.Save(spaces); err != nil {
			return err
		}
		messages, err := app.FindCollectionByNameOrId("mm_chat_messages")
		if err != nil {
			return err
		}
		messages.Fields.Add(&core.RelationField{Name: "space", CollectionId: spaces.Id, MaxSelect: 1, CascadeDelete: true, Hidden: true})
		if err := app.Save(messages); err != nil {
			return err
		}
		requests, err := app.FindCollectionByNameOrId("mm_requests")
		if err != nil {
			return err
		}
		requests.Fields.Add(&core.TextField{Name: "space_id", Max: 32})
		return app.Save(requests)
	}, func(app core.App) error {
		requests, err := app.FindCollectionByNameOrId("mm_requests")
		if err != nil {
			return err
		}
		requests.Fields.RemoveByName("space_id")
		if err := app.Save(requests); err != nil {
			return err
		}
		spaces, err := app.FindCollectionByNameOrId("mm_spaces")
		if err != nil {
			return err
		}
		rows, err := app.FindAllRecords(spaces)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := app.Delete(r); err != nil {
				return err
			}
		}
		messages, err := app.FindCollectionByNameOrId("mm_chat_messages")
		if err != nil {
			return err
		}
		messages.Fields.RemoveByName("space")
		if err := app.Save(messages); err != nil {
			return err
		}
		return app.Delete(spaces)
	})
}
