package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`CREATE TABLE mm_device_prefs (
   device TEXT PRIMARY KEY REFERENCES mm_devices(id) ON DELETE CASCADE,
   auto_open TEXT NOT NULL CHECK(auto_open IN ('projects','all','off')),
   home_set INTEGER NOT NULL CHECK(home_set IN (0,1)),
   os TEXT NOT NULL CHECK(os IN ('darwin','win32','linux')),
   updated TEXT NOT NULL
  ) WITHOUT ROWID`).Execute()
		return err
	}, func(app core.App) error {
		_, err := app.DB().NewQuery(`DROP TABLE mm_device_prefs`).Execute()
		return err
	})
}
