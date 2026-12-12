package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Temporary multiplayer passes: one Space-scoped guest credential per pass,
// completely separate from mm_devices so a guest token can never authenticate
// to company-wide MCP, SSH grants, broker, or device routes.
func init() {
	m.Register(func(app core.App) error {
		spaces, err := app.FindCollectionByNameOrId("mm_spaces")
		if err != nil {
			return err
		}
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		passes := core.NewBaseCollection("mm_space_passes")
		passes.Fields.Add(
			&core.RelationField{Name: "space", CollectionId: spaces.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.RelationField{Name: "created_by", CollectionId: users.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.TextField{Name: "guest_name", Required: true, Max: 80},
			&core.TextField{Name: "guest_handle", Max: 64},
			&core.TextField{Name: "invite_hash", Max: 64},
			&core.DateField{Name: "invite_expires_at", Required: true},
			&core.TextField{Name: "credential_hash", Max: 64},
			&core.TextField{Name: "device_label", Max: 80},
			&core.DateField{Name: "expires_at", Required: true},
			&core.DateField{Name: "revoked_at"},
			&core.DateField{Name: "exchanged_at"},
			&core.DateField{Name: "last_used_at"},
			&core.AutodateField{Name: "created", OnCreate: true},
			&core.AutodateField{Name: "updated", OnCreate: true, OnUpdate: true},
		)
		passes.AddIndex("idx_mm_space_passes_invite", true, "invite_hash", "invite_hash != ''")
		passes.AddIndex("idx_mm_space_passes_cred", true, "credential_hash", "credential_hash != ''")
		passes.AddIndex("idx_mm_space_passes_space", false, "space, revoked_at, expires_at", "")
		if err := app.Save(passes); err != nil {
			return err
		}

		messages, err := app.FindCollectionByNameOrId("mm_chat_messages")
		if err != nil {
			return err
		}
		messages.Fields.Add(&core.TextField{Name: "guest_pass", Max: 36})
		if err := app.Save(messages); err != nil {
			return err
		}

		requests, err := app.FindCollectionByNameOrId("mm_requests")
		if err != nil {
			return err
		}
		requests.Fields.Add(&core.TextField{Name: "from_role", Max: 16})
		return app.Save(requests)
	}, func(app core.App) error {
		requests, err := app.FindCollectionByNameOrId("mm_requests")
		if err != nil {
			return err
		}
		requests.Fields.RemoveByName("from_role")
		if err := app.Save(requests); err != nil {
			return err
		}
		messages, err := app.FindCollectionByNameOrId("mm_chat_messages")
		if err != nil {
			return err
		}
		messages.Fields.RemoveByName("guest_pass")
		if err := app.Save(messages); err != nil {
			return err
		}
		passes, err := app.FindCollectionByNameOrId("mm_space_passes")
		if err != nil {
			return err
		}
		return app.Delete(passes)
	})
}
