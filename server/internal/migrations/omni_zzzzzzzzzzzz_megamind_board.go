package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`CREATE TABLE IF NOT EXISTS mm_follows (owner TEXT NOT NULL, kind TEXT NOT NULL, target TEXT NOT NULL, on_value BOOLEAN NOT NULL, PRIMARY KEY(owner,kind,target)) WITHOUT ROWID`).Execute()
		return err
	}, nil)
}
