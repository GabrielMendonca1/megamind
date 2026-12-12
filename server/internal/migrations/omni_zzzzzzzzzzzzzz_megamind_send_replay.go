package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`CREATE TABLE IF NOT EXISTS mm_v7_send_replays (
   owner TEXT NOT NULL,request_id TEXT NOT NULL,message TEXT NOT NULL,delivery TEXT NOT NULL,
   PRIMARY KEY(owner,request_id)) WITHOUT ROWID`).Execute()
		return err
	}, nil)
}
