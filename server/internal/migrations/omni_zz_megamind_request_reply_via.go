package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// An empty source preserves the attribution of replies written by older hubs.
func init() {
	m.Register(func(app core.App) error {
		requests, err := app.FindCollectionByNameOrId("mm_requests")
		if err != nil {
			return err
		}
		if requests.Fields.GetByName("reply_via") != nil {
			return nil
		}
		requests.Fields.Add(&core.SelectField{Name: "reply_via", Values: []string{"session", "device"}, MaxSelect: 1})
		return app.Save(requests)
	}, func(app core.App) error {
		requests, err := app.FindCollectionByNameOrId("mm_requests")
		if err != nil {
			return err
		}
		requests.Fields.RemoveByName("reply_via")
		return app.Save(requests)
	})
}
