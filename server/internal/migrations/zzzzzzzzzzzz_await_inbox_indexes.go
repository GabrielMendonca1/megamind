package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error { return awaitInboxIndexes(app, true) }, func(app core.App) error { return awaitInboxIndexes(app, false) })
}

func awaitInboxIndexes(app core.App, up bool) error {
	for _, i := range []struct{ table, name, columns, where string }{
		{"mm_requests", "idx_mm_await_accepted", "to_kind, to_value, created", "acked_at = '' AND status = 'accepted' AND board_state = ''"},
		{"mm_requests", "idx_mm_await_task", "to_value, created", "acked_at = '' AND to_kind = 'actor' AND board_state = 'open'"},
		{"mm_requests", "idx_mm_await_update", "from_session, updated_at", "status != 'sent' AND notified_status != status AND board_state = ''"},
		{"mm_approvals", "idx_mm_await_decision", "session, decided_at, expires_at", "status != 'pending' AND notified_status != status"},
		{"mm_device_commands", "idx_mm_await_control", "session_id, created", "acked_at = ''"},
	} {
		c, err := app.FindCollectionByNameOrId(i.table)
		if err != nil {
			return err
		}
		if up {
			c.AddIndex(i.name, false, i.columns, i.where)
		} else {
			c.RemoveIndex(i.name)
		}
		if err := app.Save(c); err != nil {
			return err
		}
	}
	return nil
}
