package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Retain the recipient owner even after its session is purged. Backfill in one
// SQL statement, using the indexed session id and device/user primary keys.
func init() {
	m.Register(func(app core.App) error {
		requests, err := app.FindCollectionByNameOrId("mm_requests")
		if err != nil {
			return err
		}
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		for _, name := range []string{"to_owner", "handled_by"} {
			if requests.Fields.GetByName(name) == nil {
				requests.Fields.Add(&core.RelationField{Name: name, CollectionId: users.Id, MaxSelect: 1})
			}
		}
		if requests.Fields.GetByName("handled_by_name") == nil {
			requests.Fields.Add(&core.TextField{Name: "handled_by_name", Max: 150})
		}
		requests.AddIndex("idx_mm_requests_to_owner", false, "to_owner, created", "")
		if err := app.Save(requests); err != nil {
			return err
		}
		_, err = app.DB().NewQuery(`UPDATE mm_requests SET to_owner = COALESCE(CASE to_kind
   WHEN 'actor' THEN (SELECT id FROM users WHERE id = mm_requests.to_value)
   WHEN 'device' THEN (SELECT owner FROM mm_devices WHERE id = mm_requests.to_value)
   WHEN 'session' THEN (SELECT owner FROM mm_agents WHERE session_id = mm_requests.to_value)
   END, '') WHERE to_owner = ''`).Execute()
		return err
	}, func(app core.App) error {
		requests, err := app.FindCollectionByNameOrId("mm_requests")
		if err != nil {
			return err
		}
		requests.RemoveIndex("idx_mm_requests_to_owner")
		for _, name := range []string{"to_owner", "handled_by", "handled_by_name"} {
			requests.Fields.RemoveByName(name)
		}
		return app.Save(requests)
	})
}
