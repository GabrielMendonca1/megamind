package migrations

import m "github.com/pocketbase/pocketbase/migrations"

func init() {
	// Reconcile pre-canary snapshots that already ran the original v7 migrations.
	// On a fresh upgrade the consolidation migration has already done the work.
	m.Register(omniV7HistorySchema, nil)
}
