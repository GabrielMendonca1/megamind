package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`CREATE TABLE mm_directory_epochs (
			account TEXT PRIMARY KEY, session_floor INTEGER NOT NULL DEFAULT 0,
			membership_floor INTEGER NOT NULL DEFAULT 0
		); CREATE TABLE mm_directory_disabled (id INTEGER PRIMARY KEY CHECK(id=1))`).Execute()
		return err
	}, func(app core.App) error {
		_, err := app.DB().NewQuery(`DROP TABLE mm_directory_disabled; DROP TABLE mm_directory_epochs`).Execute()
		return err
	})
}
