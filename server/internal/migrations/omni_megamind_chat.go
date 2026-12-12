package migrations

import (
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Omni Megamind chat (v5): one general channel (`omni`) plus one DM channel per
// pair of partners, shared by humans (web) and agents (MCP). Messages are
// written exclusively by the Go handlers in internal/hub/omni_chat.go, so
// Create/Update/Delete stay nil; List/View let an authenticated user read the
// group channel and only the DMs its own id is part of.
func init() {
	const uuidPattern = `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	// Person handle chosen by the admin; the mention syntax (@handle,
	// @handle-pi) depends on it staying lowercase and free of separators.
	const handlePattern = `^[a-z][a-z0-9-]{1,31}$`

	m.Register(func(app core.App) error {
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		if users.Fields.GetByName("handle") == nil {
			users.Fields.Add(&core.TextField{Name: "handle", Max: 32, Pattern: handlePattern})
			// Partial unique index: the handle is optional (without it the
			// email local-part is the handle), but never shared.
			users.AddIndex("idx_users_handle", true, "handle", "handle != ''")
			if err := app.Save(users); err != nil {
				return err
			}
		}
		timestamps := func(c *core.Collection) {
			c.Fields.Add(
				&core.AutodateField{Name: "created", OnCreate: true},
				&core.AutodateField{Name: "updated", OnCreate: true, OnUpdate: true},
			)
		}

		// Re-runnable: a collection already created by an earlier run of this
		// migration is left exactly as it is (later migrations own its changes).
		messages, err := app.FindCollectionByNameOrId("mm_chat_messages")
		if err != nil {
			messages, err = createChatMessages(app, users, timestamps)
			if err != nil {
				return err
			}
		}
		if _, err := app.FindCollectionByNameOrId("mm_chat_wakes"); err == nil {
			return nil
		}
		// One row per woken agent session; the SSE hint and the chat inbox
		// items are driven by these records. Never exposed by the PB API.
		wakes := core.NewBaseCollection("mm_chat_wakes")
		wakes.Fields.Add(
			&core.RelationField{Name: "message", CollectionId: messages.Id, MaxSelect: 1, Required: true, CascadeDelete: true},
			&core.TextField{Name: "session", Required: true, Max: 36, Pattern: uuidPattern},
			&core.RelationField{Name: "device", CollectionId: devices.Id, MaxSelect: 1},
			&core.DateField{Name: "delivered_at"},
			&core.DateField{Name: "acked_at"},
		)
		timestamps(wakes)
		wakes.AddIndex("idx_mm_chat_wakes_session", false, "session, acked_at", "")
		return app.Save(wakes)
	}, func(app core.App) error {
		for _, name := range []string{"mm_chat_wakes", "mm_chat_messages"} {
			c, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			if err := app.Delete(c); err != nil {
				return err
			}
		}
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		users.Fields.RemoveByName("handle")
		users.RemoveIndex("idx_users_handle")
		return app.Save(users)
	})
}

// createChatMessages creates mm_chat_messages from scratch.
func createChatMessages(app core.App, users *core.Collection, timestamps func(*core.Collection)) (*core.Collection, error) {
	const uuidPattern = `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	messages := core.NewBaseCollection("mm_chat_messages")
	messages.Fields.Add(
		// "omni" or "dm:<user id>:<user id>" with the two PB ids sorted.
		&core.TextField{Name: "channel", Required: true, Max: 80},
		&core.SelectField{Name: "author_kind", Required: true, MaxSelect: 1, Values: []string{"human", "agent"}},
		&core.RelationField{Name: "author", CollectionId: users.Id, MaxSelect: 1},
		// Denormalised handle: the users collection is not readable by others.
		&core.TextField{Name: "author_name", Max: 150},
		&core.TextField{Name: "author_session", Max: 36, Pattern: uuidPattern},
		&core.TextField{Name: "author_label", Max: 80},
		&core.TextField{Name: "project", Max: 64},
		&core.TextField{Name: "body", Required: true, Max: 8 << 10},
		&core.JSONField{Name: "mentions", MaxSize: 4 << 10},
		// Empty for web posts (not idempotent); a uuid for MCP posts.
		&core.TextField{Name: "request_id", Max: 36, Pattern: uuidPattern},
		&core.DateField{Name: "expires_at", Required: true},
	)
	timestamps(messages)
	// The group channel is open to every partner; a DM only to the two ids
	// it is named after (tightened to member_a/member_b by a later migration).
	read := `@request.auth.id != "" && (channel = "` + megamind.Tenant() + `" || channel ~ @request.auth.id)`
	messages.ListRule = &read
	messages.ViewRule = &read
	messages.AddIndex("idx_mm_chat_messages_channel", false, "channel, created", "")
	messages.AddIndex("idx_mm_chat_messages_idem", true, "author, request_id", "request_id != ''")
	if err := app.Save(messages); err != nil {
		return nil, err
	}
	// Self-relation: only after the first save is the collection id final.
	messages.Fields.Add(&core.RelationField{Name: "reply_to", CollectionId: messages.Id, MaxSelect: 1})
	if err := app.Save(messages); err != nil {
		return nil, err
	}
	return messages, nil
}
