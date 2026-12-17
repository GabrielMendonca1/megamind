package migrations

import (
	"slices"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Additive change: existing failures (including free-form result text) are
// not evidence of cancellation. Only new sender cancellations use this state.
func init() {
	m.Register(func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_requests")
		if err != nil {
			return err
		}
		status := c.Fields.GetByName("status").(*core.SelectField)
		if slices.Contains(status.Values, "cancelled") {
			return nil
		}
		status.Values = append(status.Values, "cancelled")
		return app.Save(c)
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("mm_requests")
		if err != nil {
			return err
		}
		if _, err := app.DB().NewQuery(`UPDATE mm_requests SET status='failed',notified_status=CASE WHEN notified_status='cancelled' THEN 'failed' ELSE notified_status END WHERE status='cancelled'`).Execute(); err != nil {
			return err
		}
		status := c.Fields.GetByName("status").(*core.SelectField)
		status.Values = slices.DeleteFunc(status.Values, func(v string) bool { return v == "cancelled" })
		return app.Save(c)
	})
}
