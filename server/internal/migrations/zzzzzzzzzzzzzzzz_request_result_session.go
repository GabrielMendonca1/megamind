package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		requests, err := app.FindCollectionByNameOrId("mm_requests")
		if err != nil {
			return err
		}
		// No backfill: the last handler may not have written the retained result.
		requests.Fields.Add(&core.TextField{Name: "result_session_id", Max: 36, Hidden: true})
		return app.Save(requests)
	}, func(app core.App) error {
		requests, err := app.FindCollectionByNameOrId("mm_requests")
		if err != nil {
			return err
		}
		requests.Fields.RemoveByName("result_session_id")
		return app.Save(requests)
	})
}
