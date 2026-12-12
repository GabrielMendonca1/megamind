package migrations

import (
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// DM privacy no longer depends on reading the channel id. `channel ~
// @request.auth.id` is a LIKE over a string the handlers build, so any id that
// happens to be a substring of another one (or of the group name) could widen
// the rule. The two sides of a DM become real relation fields, written by the
// post path, and the List/View rule compares ids instead of matching text.
func init() {
	m.Register(func(app core.App) error {
		tightened := `@request.auth.id != "" && (channel = "` + megamind.Tenant() + `" || member_a = @request.auth.id || member_b = @request.auth.id)`
		messages, err := app.FindCollectionByNameOrId("mm_chat_messages")
		if err != nil {
			return err
		}
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		for _, name := range []string{"member_a", "member_b"} {
			if messages.Fields.GetByName(name) == nil {
				messages.Fields.Add(&core.RelationField{Name: name, CollectionId: users.Id, MaxSelect: 1})
			}
		}
		messages.ListRule = &tightened
		messages.ViewRule = &tightened
		messages.AddIndex("idx_mm_chat_messages_members", false, "member_a, member_b", "")
		if err := app.Save(messages); err != nil {
			return err
		}
		// Backfill: every DM already stored carries the two ids in its channel
		// ("dm:<a>:<b>" with the ids sorted), which is exactly what the new
		// fields hold.
		_, err = app.DB().NewQuery(`UPDATE mm_chat_messages
			SET member_a = substr(channel, 4, instr(substr(channel, 4), ':') - 1),
			    member_b = substr(channel, instr(substr(channel, 4), ':') + 4)
			WHERE channel LIKE 'dm:%' AND instr(substr(channel, 4), ':') > 0`).Execute()
		return err
	}, func(app core.App) error {
		previous := `@request.auth.id != "" && (channel = "` + megamind.Tenant() + `" || channel ~ @request.auth.id)`
		messages, err := app.FindCollectionByNameOrId("mm_chat_messages")
		if err != nil {
			return err
		}
		messages.Fields.RemoveByName("member_a")
		messages.Fields.RemoveByName("member_b")
		messages.RemoveIndex("idx_mm_chat_messages_members")
		messages.ListRule = &previous
		messages.ViewRule = &previous
		return app.Save(messages)
	})
}
