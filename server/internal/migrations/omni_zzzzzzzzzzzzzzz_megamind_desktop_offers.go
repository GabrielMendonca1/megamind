package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`ALTER TABLE mm_inbox_notified ADD COLUMN pending_version TEXT NOT NULL DEFAULT ''`).Execute()
		return err
	}, nil)
}
