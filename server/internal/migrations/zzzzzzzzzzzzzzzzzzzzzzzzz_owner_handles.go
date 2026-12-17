package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Refresh cached email local-parts only. Never rewrite a guest's name,
// free text, identity or address. Older binaries can read these rows as-is.
func init() {
	m.Register(func(app core.App) error {
		for _, table := range []string{"mm_agents", "mm_approvals", "mm_handoffs", "mm_claims", "mm_time_entries", "mm_messages", "mm_requests"} {
			owner := "owner"
			if table == "mm_messages" || table == "mm_requests" {
				owner = "from_owner"
			}
			_, err := app.DB().NewQuery(`UPDATE ` + table + ` AS r SET ` + owner + `_name=lower(trim(u.handle)) FROM users AS u
    WHERE r.` + owner + `=u.id AND trim(u.handle)!='' AND instr(u.email,'@')>1
      AND r.` + owner + `_name=substr(u.email,1,instr(u.email,'@')-1)
      AND r.` + owner + `_name!=lower(trim(u.handle))`).Execute()
			if err != nil {
				return err
			}
		}
		return nil
	}, nil)
}
