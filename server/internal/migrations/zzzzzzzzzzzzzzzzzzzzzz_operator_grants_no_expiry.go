package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Operator grants no longer expire: connecting is the consent and it lasts
// until the person revokes it. Grants that were never revoked lose their date,
// including the ones past it (their 30/90 days were the only reason they
// stopped). Revoked grants stay revoked. Idempotent; the down step keeps the
// data (an older hub reads an empty date as expired, which fails closed).
func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`UPDATE mm_operator_grants SET expires_at = '' WHERE revoked_at = '' AND expires_at != ''`).Execute()
		return err
	}, func(app core.App) error { return nil })
}
