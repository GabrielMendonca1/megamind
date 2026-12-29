package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// The key with which the person at a computer approves (docs/design/teams.md).
func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`CREATE TABLE IF NOT EXISTS approval_keys (
  device TEXT PRIMARY KEY, person TEXT NOT NULL, key TEXT NOT NULL, created TEXT NOT NULL) WITHOUT ROWID`).Execute()
		return err
	}, nil, "0006_approval_keys.go")
}
