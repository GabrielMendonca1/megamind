package migrations

import (
	"slices"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() { m.Register(omniV7HistorySchema, nil) }

// PocketBase rebuilds collection indexes on a schema change. Batch the new
// fields and indexes so a pre-v7 hub saves each history collection once.
func omniV7HistorySchema(app core.App) error {
	for _, table := range []string{"mm_messages", "mm_chat_messages", "mm_requests"} {
		c, err := app.FindCollectionByNameOrId(table)
		if err != nil {
			return err
		}
		changed := false
		add := func(fields ...core.Field) {
			for _, field := range fields {
				if c.Fields.GetByName(field.GetName()) == nil {
					c.Fields.Add(field)
					changed = true
				}
			}
		}
		add(&core.JSONField{Name: "parts", MaxSize: 64 << 10}, &core.JSONField{Name: "refs", MaxSize: 64 << 10},
			&core.TextField{Name: "repo_key", Max: 200}, &core.TextField{Name: "thread_id", Max: 40}, &core.TextField{Name: "room_id", Max: 200}, &core.BoolField{Name: "operator_origin"})
		switch table {
		case "mm_messages", "mm_chat_messages":
			add(&core.TextField{Name: "private_session", Max: 36, Hidden: true})
		case "mm_requests":
			if c.Fields.GetByName("board_state") == nil {
				for _, target := range []**string{&c.ListRule, &c.ViewRule} {
					if *target != nil {
						rule := "(" + **target + ") && board_state = ''"
						*target = &rule
					}
				}
			}
			add(&core.TextField{Name: "board_state", Max: 8}, &core.NumberField{Name: "revision", OnlyInt: true}, &core.TextField{Name: "claim_session", Max: 36}, &core.TextField{Name: "body_provenance", Max: 20}, &core.BoolField{Name: "browser_origin"})
		}
		before := slices.Clone(c.Indexes)
		for _, key := range []string{"room", "thread"} {
			name := "idx_" + table + "_" + key + "_history"
			if table == "mm_requests" || table == "mm_messages" && key == "room" {
				c.RemoveIndex(name) // no history query uses this index
			} else {
				c.AddIndex(name, false, key+"_id,created,id", key+"_id != ''")
			}
		}
		if table == "mm_requests" && c.GetIndex("idx_mm_requests_board") == "" {
			c.AddIndex("idx_mm_requests_board", false, "room_id,board_state,id", `board_state != ''`)
		}
		if changed || !slices.Equal(before, c.Indexes) {
			if err := app.Save(c); err != nil {
				return err
			}
		}
	}
	return nil
}
