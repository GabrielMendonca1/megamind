package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`CREATE TABLE mm_ops_exec_audit (
 event_id TEXT PRIMARY KEY, execution_id TEXT NOT NULL, company TEXT NOT NULL, phase TEXT NOT NULL,
 user TEXT NOT NULL, vm TEXT NOT NULL, command TEXT NOT NULL, started TEXT NOT NULL, ended TEXT NOT NULL,
 exit_code INTEGER, UNIQUE(execution_id,phase));
 CREATE TRIGGER mm_ops_exec_no_update BEFORE UPDATE ON mm_ops_exec_audit BEGIN SELECT RAISE(ABORT,'append only'); END;
 CREATE TRIGGER mm_ops_exec_no_delete BEFORE DELETE ON mm_ops_exec_audit BEGIN SELECT RAISE(ABORT,'append only'); END;`).Execute()
		return err
	}, nil)
}
