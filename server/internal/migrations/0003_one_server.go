package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Tables of the protocol between a site and a hub. A company is opened by its
// server, which tells it about members directly.
func init() {
	m.Register(func(app core.App) error {
		for _, table := range []string{"mm_directory_replays", "mm_directory_exchanges", "mm_directory_epochs",
			"mm_directory_disabled", "mm_directory_link_reviews", "mm_directory_removed_legacy", "mm_directory_settings"} {
			if _, err := app.DB().NewQuery("DROP TABLE IF EXISTS " + table).Execute(); err != nil {
				return err
			}
		}
		return nil
	}, nil, "0003_one_server.go")
}
