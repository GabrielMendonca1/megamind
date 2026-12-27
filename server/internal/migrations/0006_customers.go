package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// A customer of the company, or a lead, with the keys of its projects.
// monthly is in whole reais; NULL is a value nobody has said yet.
func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`CREATE TABLE IF NOT EXISTS customers (
  name TEXT PRIMARY KEY COLLATE NOCASE, stage TEXT NOT NULL, monthly INTEGER, projects TEXT NOT NULL DEFAULT '[]',
  next_step TEXT NOT NULL DEFAULT '', next_on TEXT NOT NULL DEFAULT '', note TEXT NOT NULL DEFAULT '',
  updated TEXT NOT NULL, updated_by TEXT NOT NULL) WITHOUT ROWID`).Execute()
		return err
	}, nil, "0006_customers.go")
}
