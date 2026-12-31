package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// The hive in the app of the terminal (docs/design/mm-app.md): how often it
// looks (0 of a team that is not the hive), what each computer that runs or could
// run it says of itself, and the confirmations that were used.
func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`ALTER TABLE teams ADD COLUMN look_minutes INTEGER NOT NULL DEFAULT 0;
UPDATE teams SET look_minutes = 15 WHERE kind = 'hive';
CREATE TABLE hive_states (device TEXT PRIMARY KEY, state TEXT NOT NULL, at TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE used_signatures (message TEXT PRIMARY KEY, until TEXT NOT NULL) WITHOUT ROWID;`).Execute()
		return err
	}, nil, "0008_hive_v2.go")
}
