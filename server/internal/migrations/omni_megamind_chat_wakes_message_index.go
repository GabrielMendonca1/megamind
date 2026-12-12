package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`CREATE INDEX IF NOT EXISTS idx_mm_chat_wakes_message ON mm_chat_wakes (message)`).Execute()
		return err
	}, nil)
}
