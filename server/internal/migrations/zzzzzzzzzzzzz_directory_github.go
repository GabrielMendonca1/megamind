package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		projects, err := app.FindCollectionByNameOrId("mm_projects")
		if err != nil {
			return err
		}
		projects.Fields.Add(&core.SelectField{Name: "source", Values: []string{"github", "manual"}, MaxSelect: 1})
		if err := app.Save(projects); err != nil {
			return err
		}
		// Raw SQL settings are not a PocketBase collection and have no API projection.
		_, err = app.DB().NewQuery(`
   ALTER TABLE mm_directory_settings ADD COLUMN github_rev INTEGER NOT NULL DEFAULT 0;
   ALTER TABLE mm_directory_settings ADD COLUMN github_org TEXT NOT NULL DEFAULT '';
   ALTER TABLE mm_directory_settings ADD COLUMN github_org_id INTEGER NOT NULL DEFAULT 0;
   ALTER TABLE mm_directory_settings ADD COLUMN github_installation_id INTEGER NOT NULL DEFAULT 0;
   ALTER TABLE mm_directory_settings ADD COLUMN github_token TEXT NOT NULL DEFAULT '';
   ALTER TABLE mm_directory_settings ADD COLUMN github_expires_at TEXT NOT NULL DEFAULT '';
  `).Execute()
		return err
	}, func(app core.App) error {
		_, err := app.DB().NewQuery(`
   ALTER TABLE mm_directory_settings DROP COLUMN github_expires_at;
   ALTER TABLE mm_directory_settings DROP COLUMN github_token;
   ALTER TABLE mm_directory_settings DROP COLUMN github_installation_id;
   ALTER TABLE mm_directory_settings DROP COLUMN github_org_id;
   ALTER TABLE mm_directory_settings DROP COLUMN github_org;
   ALTER TABLE mm_directory_settings DROP COLUMN github_rev;
  `).Execute()
		if err != nil {
			return err
		}
		projects, err := app.FindCollectionByNameOrId("mm_projects")
		if err != nil {
			return err
		}
		projects.Fields.RemoveByName("source")
		return app.Save(projects)
	}, "zzzzzzzzzzzzz_directory_github.go")
}
