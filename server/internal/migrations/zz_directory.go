package migrations

import (
	"errors"
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		devices.Fields.GetByName("source").(*core.SelectField).Values = []string{"oauth", "exchange"}
		if err := app.Save(devices); err != nil {
			return err
		}
		members := core.NewBaseCollection("mm_members")
		members.Fields.Add(&core.TextField{Name: "account", Required: true, Max: 24}, &core.TextField{Name: "user", Required: true, Max: 15},
			// PocketBase NumberField converts through float64; retain the full int64 as decimal text.
			&core.TextField{Name: "rev", Required: true, Max: 19}, &core.TextField{Name: "body_hash", Max: 64},
			&core.SelectField{Name: "role", Required: true, MaxSelect: 1, Values: []string{"owner", "creator"}},
			&core.SelectField{Name: "state", Required: true, MaxSelect: 1, Values: []string{"active", "removed"}})
		members.AddIndex("idx_mm_members_account", true, "account", "")
		members.AddIndex("idx_mm_members_user", true, "user", "")
		if err := app.Save(members); err != nil {
			return err
		}
		_, err = app.DB().NewQuery(`
   CREATE TABLE mm_directory_settings (id INTEGER PRIMARY KEY CHECK (id=1), enforced INTEGER NOT NULL CHECK(enforced IN (0,1)));
   INSERT INTO mm_directory_settings VALUES (1,0);
   CREATE TABLE mm_directory_replays (signature TEXT PRIMARY KEY, expires INTEGER NOT NULL, status INTEGER NOT NULL, body TEXT NOT NULL);
   CREATE INDEX idx_mm_directory_replays_expiry ON mm_directory_replays(expires);
   CREATE TABLE mm_directory_exchanges (jti TEXT PRIMARY KEY, account TEXT NOT NULL, hash TEXT NOT NULL, device TEXT NOT NULL, user TEXT NOT NULL, role TEXT NOT NULL, issued INTEGER NOT NULL);
   CREATE INDEX idx_mm_directory_exchanges_rate ON mm_directory_exchanges(account, issued);
   CREATE TABLE mm_directory_outbox (id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, slug TEXT NOT NULL, user TEXT NOT NULL, account TEXT NOT NULL, rev INTEGER NOT NULL, created_at TEXT NOT NULL);
   CREATE TABLE mm_directory_removed_legacy (user TEXT PRIMARY KEY);`).Execute()
		if err != nil {
			return err
		}
		return megamind.ImportDirectoryLinks(app, "directory-links.json")
	}, func(app core.App) error {
		var enforced int
		if err := app.DB().NewQuery(`SELECT enforced FROM mm_directory_settings WHERE id=1`).Row(&enforced); err != nil {
			return err
		}
		if enforced != 0 {
			return errors.New("cannot migrate down an enforced directory")
		}
		if _, err := app.DB().NewQuery(`UPDATE mm_devices SET revoked_at=strftime('%Y-%m-%d %H:%M:%fZ','now') WHERE source='exchange' AND revoked_at='';
    DROP TABLE mm_directory_settings; DROP TABLE mm_directory_replays; DROP TABLE mm_directory_exchanges; DROP TABLE mm_directory_outbox; DROP TABLE mm_directory_removed_legacy;`).Execute(); err != nil {
			return err
		}
		members, err := app.FindCollectionByNameOrId("mm_members")
		if err != nil {
			return err
		}
		if err := app.Delete(members); err != nil {
			return err
		}
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		devices.Fields.GetByName("source").(*core.SelectField).Values = []string{"oauth"}
		return app.Save(devices)
	})
}
