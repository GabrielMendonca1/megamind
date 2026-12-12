package migrations

import (
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		clients, err := app.FindCollectionByNameOrId("mm_oauth_clients")
		if err != nil {
			return err
		}
		clients.Fields.Add(&core.DateField{Name: "last_used_at"})
		if err := app.Save(clients); err != nil {
			return err
		}
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		devices.Fields.Add(
			&core.TextField{Name: "oauth_audience", Max: 2048},
			&core.RelationField{Name: "oauth_client", CollectionId: clients.Id, MaxSelect: 1},
		)
		devices.AddIndex("idx_mm_devices_oauth_client", false, "oauth_client", "")
		if err := app.Save(devices); err != nil {
			return err
		}
		// Never infer the audience for a token issued before this migration.
		now := time.Now().UTC().Format("2006-01-02 15:04:05.000Z")
		if _, err := app.DB().NewQuery(`UPDATE mm_devices
			SET ssh_public_key = '', revoked_at = COALESCE(NULLIF(revoked_at, ''), {:now})
			WHERE source = 'oauth'`).Bind(dbx.Params{"now": now}).Execute(); err != nil {
			return err
		}
		if _, err := app.DB().NewQuery(`DELETE FROM mm_oauth_codes`).Execute(); err != nil {
			return err
		}
		_, err = app.DB().NewQuery(`UPDATE mm_oauth_clients SET last_used_at = {:now}`).Bind(dbx.Params{"now": now}).Execute()
		return err
	}, func(app core.App) error {
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		// Older code accepts OAuth bearers on device routes. Revoke before rollback.
		if _, err := app.DB().NewQuery(`UPDATE mm_devices
			SET ssh_public_key = '', revoked_at = COALESCE(NULLIF(revoked_at, ''), strftime('%Y-%m-%d %H:%M:%fZ','now'))
			WHERE source = 'oauth'`).Execute(); err != nil {
			return err
		}
		if _, err := app.DB().NewQuery(`DELETE FROM mm_oauth_codes`).Execute(); err != nil {
			return err
		}
		devices.RemoveIndex("idx_mm_devices_oauth_client")
		devices.Fields.RemoveByName("oauth_audience")
		devices.Fields.RemoveByName("oauth_client")
		if err := app.Save(devices); err != nil {
			return err
		}
		clients, err := app.FindCollectionByNameOrId("mm_oauth_clients")
		if err != nil {
			return err
		}
		clients.Fields.RemoveByName("last_used_at")
		return app.Save(clients)
	})
}
