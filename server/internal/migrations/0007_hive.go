package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// The hive (docs/design/hive.md): one team of another kind, what it notices, how
// each project is checked before a landing, who does not want its messages, and
// which sessions saw words from outside.
func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`ALTER TABLE teams ADD COLUMN kind TEXT NOT NULL DEFAULT '';
CREATE TABLE signals (
  key TEXT PRIMARY KEY, kind TEXT NOT NULL, project TEXT NOT NULL,
  title TEXT NOT NULL DEFAULT '', ref TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL, task TEXT NOT NULL DEFAULT '', outside INTEGER NOT NULL DEFAULT 0,
  text TEXT NOT NULL DEFAULT '', tries INTEGER NOT NULL DEFAULT 0,
  seen_at TEXT NOT NULL, updated TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE land_rules (
  project TEXT PRIMARY KEY, branch TEXT NOT NULL, command TEXT NOT NULL,
  web INTEGER NOT NULL DEFAULT 0, live INTEGER NOT NULL DEFAULT 1,
  by TEXT NOT NULL, updated TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE person_prefs (
  person TEXT PRIMARY KEY, hive_quiet INTEGER NOT NULL DEFAULT 0, updated TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE outside_sessions (session TEXT PRIMARY KEY) WITHOUT ROWID;`).Execute()
		return err
	}, nil, "0007_hive.go")
}
