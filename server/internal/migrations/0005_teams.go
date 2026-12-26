package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// A team is an address with a job, a memory and an optional daily limit
// (docs/design/teams.md). Its tasks, runs and approvals are items.
func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`CREATE TABLE IF NOT EXISTS teams (
  name TEXT PRIMARY KEY, job TEXT NOT NULL, project TEXT NOT NULL DEFAULT '',
  owner TEXT NOT NULL, device TEXT NOT NULL, model TEXT NOT NULL, reviewer TEXT NOT NULL DEFAULT '',
  limit_usd REAL NOT NULL DEFAULT 0, web INTEGER NOT NULL DEFAULT 0,
  schedule TEXT NOT NULL DEFAULT '', schedule_text TEXT NOT NULL DEFAULT '', tz TEXT NOT NULL DEFAULT 'UTC',
  memory TEXT NOT NULL DEFAULT '', enabled INTEGER NOT NULL DEFAULT 0,
  fired_at TEXT NOT NULL DEFAULT '', created TEXT NOT NULL, updated TEXT NOT NULL) WITHOUT ROWID`).Execute()
		return err
	}, nil, "0005_teams.go")
}
