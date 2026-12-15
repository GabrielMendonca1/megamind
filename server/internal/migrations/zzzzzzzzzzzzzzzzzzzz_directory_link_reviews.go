package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Audit and idempotency for reviewed legacy links (directory contract §4.3.1).
// Rows are never deleted: they record who approved which exact pair.
func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`CREATE TABLE IF NOT EXISTS mm_directory_link_reviews (
 review TEXT PRIMARY KEY, account TEXT NOT NULL, user TEXT NOT NULL, reviewer TEXT NOT NULL,
 reviewer_user TEXT NOT NULL, rev INTEGER NOT NULL, fingerprint TEXT NOT NULL, created_at TEXT NOT NULL)`).Execute()
		return err
	}, func(app core.App) error {
		_, err := app.DB().NewQuery(`DROP TABLE IF EXISTS mm_directory_link_reviews`).Execute()
		return err
	})
}
