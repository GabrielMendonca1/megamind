package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// The queue of removals that a separate service read.
func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery("DROP TABLE IF EXISTS mm_directory_outbox").Execute()
		return err
	}, nil, "0004_no_broker.go")
}
