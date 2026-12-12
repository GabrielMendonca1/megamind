package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Adds indexes for hot-path presence, device lookup and outbox queries. Open
// actor requests already use idx_mm_requests_pending_actor (inbox_compat).
func init() {
	change := func(app core.App, up bool) error {
		type idxSpec struct {
			table, name, columns, where string
		}
		specs := []idxSpec{
			{"mm_devices", "idx_mm_devices_owner", "owner", ""},
			{"mm_requests", "idx_mm_requests_from_owner_created", "from_owner, created DESC", ""},
			{"mm_agents", "idx_mm_agents_closed_last_seen", "closed, last_seen DESC", ""},
		}
		byTable := map[string][]idxSpec{}
		for _, s := range specs {
			byTable[s.table] = append(byTable[s.table], s)
		}
		for table, list := range byTable {
			c, err := app.FindCollectionByNameOrId(table)
			if err != nil {
				return err
			}
			for _, s := range list {
				if up {
					c.AddIndex(s.name, false, s.columns, s.where)
				} else {
					c.RemoveIndex(s.name)
				}
			}
			if err := app.Save(c); err != nil {
				return err
			}
		}
		return nil
	}
	m.Register(func(app core.App) error { return change(app, true) }, func(app core.App) error { return change(app, false) })
}
