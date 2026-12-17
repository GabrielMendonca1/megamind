package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// The event log behind MCP Events (io.modelcontextprotocol/events): one row
// per upstream change, in commit order. seq is the durable cursor; rows are
// pruned after the retention window and pruned_through records how far, so a
// reader with an older cursor learns that it missed events (truncated).
// Plain tables: no PocketBase collection, no realtime, no API rules.
func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`
   CREATE TABLE IF NOT EXISTS mm_event_log(seq INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, kind TEXT NOT NULL,
     session TEXT NOT NULL DEFAULT '', owner TEXT NOT NULL DEFAULT '', room TEXT NOT NULL DEFAULT '', space TEXT NOT NULL DEFAULT '',
     audience TEXT NOT NULL DEFAULT '', private INTEGER NOT NULL DEFAULT 0, ref TEXT NOT NULL DEFAULT '', dedupe TEXT, data TEXT NOT NULL);
   CREATE UNIQUE INDEX IF NOT EXISTS mm_event_log_dedupe ON mm_event_log(dedupe) WHERE dedupe IS NOT NULL;
   CREATE INDEX IF NOT EXISTS mm_event_log_session ON mm_event_log(session, kind, seq);
   CREATE INDEX IF NOT EXISTS mm_event_log_at ON mm_event_log(at);
   CREATE TABLE IF NOT EXISTS mm_event_log_meta(id INTEGER PRIMARY KEY CHECK(id=1), pruned_through INTEGER NOT NULL);
   INSERT OR IGNORE INTO mm_event_log_meta VALUES(1, 0);
  `).Execute()
		return err
	}, func(app core.App) error {
		_, err := app.DB().NewQuery(`DROP TABLE IF EXISTS mm_event_log; DROP TABLE IF EXISTS mm_event_log_meta;`).Execute()
		return err
	})
}
