package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`CREATE TABLE IF NOT EXISTS mm_v7_composed (owner TEXT NOT NULL, request_id TEXT NOT NULL, collection TEXT NOT NULL, item TEXT NOT NULL, PRIMARY KEY(owner,request_id)) WITHOUT ROWID`).Execute()
		return err
	}, nil)
}
