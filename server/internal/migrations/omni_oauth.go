package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		devices.Fields.Add(&core.SelectField{Name: "source", Values: []string{"oauth"}, MaxSelect: 1})
		if err := app.Save(devices); err != nil {
			return err
		}
		// New base collections have nil (locked) API rules.
		clients := core.NewBaseCollection("mm_oauth_clients")
		clients.Fields.Add(
			&core.TextField{Name: "client_id", Required: true, Max: 43},
			&core.TextField{Name: "client_name", Required: true, Max: 60},
			&core.JSONField{Name: "redirect_uris", Required: true, MaxSize: 16384},
			&core.BoolField{Name: "allow_refresh"},
		)
		clients.AddIndex("idx_mm_oauth_clients_identifier", true, "client_id", "")
		if err := app.Save(clients); err != nil {
			return err
		}
		text := func(name string, max int) *core.TextField {
			return &core.TextField{Name: name, Max: max, Required: true}
		}
		relation := func(name, collectionID string) *core.RelationField {
			return &core.RelationField{Name: name, CollectionId: collectionID, MaxSelect: 1, Required: true, CascadeDelete: true}
		}
		codes := core.NewBaseCollection("mm_oauth_codes")
		codes.Fields.Add(
			text("secret_hash", 64), relation("client", clients.Id), relation("owner", users.Id),
			text("redirect_uri", 2048), text("resource", 2048), text("challenge", 43),
			&core.DateField{Name: "expires_at", Required: true},
		)
		codes.AddIndex("idx_mm_oauth_codes_hash", true, "secret_hash", "")
		codes.AddIndex("idx_mm_oauth_codes_expiry", false, "expires_at", "")
		if err := app.Save(codes); err != nil {
			return err
		}
		refresh := core.NewBaseCollection("mm_oauth_refresh")
		refresh.Fields.Add(
			text("secret_hash", 64), relation("client", clients.Id), relation("device", devices.Id), text("resource", 2048),
			&core.DateField{Name: "expires_at", Required: true}, &core.DateField{Name: "used_at"},
		)
		refresh.AddIndex("idx_mm_oauth_refresh_hash", true, "secret_hash", "")
		refresh.AddIndex("idx_mm_oauth_refresh_expiry", false, "expires_at", "")
		return app.Save(refresh)
	}, func(app core.App) error {
		for _, name := range []string{"mm_oauth_refresh", "mm_oauth_codes", "mm_oauth_clients"} {
			c, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			if err := app.Delete(c); err != nil {
				return err
			}
		}
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		// Rollback must not leave an OAuth access token usable as a regular device.
		if _, err := app.DB().NewQuery(`UPDATE mm_devices SET revoked_at = strftime('%Y-%m-%d %H:%M:%fZ', 'now')
			WHERE source = 'oauth' AND revoked_at = ''`).Execute(); err != nil {
			return err
		}
		devices.Fields.RemoveByName("source")
		return app.Save(devices)
	})
}
