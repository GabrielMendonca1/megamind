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
		projects.Fields.Add(&core.BoolField{Name: "hidden"}, &core.BoolField{Name: "manual_hidden"}, &core.TextField{Name: "added_by", Max: 15}, &core.JSONField{Name: "legacy_meta", MaxSize: 8 << 10})
		if err := app.Save(projects); err != nil {
			return err
		}
		// The existing collection is the legacy MCP projection. Its immutable
		// public ID is key; the internal PocketBase ID and metadata stay intact.
		_, err = app.DB().NewQuery(`
   UPDATE mm_projects SET legacy_meta=json_object('status',status);
   CREATE TABLE mm_project_repos(project TEXT NOT NULL REFERENCES mm_projects(key) ON DELETE CASCADE,
     github_repo_id INTEGER UNIQUE, repo_url TEXT NOT NULL, present INTEGER NOT NULL DEFAULT 1,
     PRIMARY KEY(project,repo_url));
   CREATE INDEX mm_project_repos_url ON mm_project_repos(repo_url);
   INSERT INTO mm_project_repos(project,repo_url)
     SELECT p.key,'https://' || j.value FROM mm_projects p,json_each(p.repos) j;
   CREATE TABLE mm_ops_manual(id INTEGER PRIMARY KEY CHECK(id=1), manual TEXT NOT NULL);
   INSERT INTO mm_ops_manual VALUES(1,'');
   CREATE TABLE mm_ops_activity(event_id TEXT PRIMARY KEY,user TEXT NOT NULL,vm TEXT NOT NULL,
     preview TEXT NOT NULL, hmac TEXT NOT NULL, created TEXT NOT NULL);
   CREATE INDEX mm_ops_activity_created ON mm_ops_activity(created,event_id);
   CREATE INDEX mm_directory_outbox_broker ON mm_directory_outbox(slug,kind,id);
  `).Execute()
		return err
	}, func(app core.App) error {
		if _, err := app.DB().NewQuery(`DROP INDEX mm_directory_outbox_broker; DROP TABLE mm_ops_activity; DROP TABLE mm_ops_manual; DROP TABLE mm_project_repos;`).Execute(); err != nil {
			return err
		}
		projects, err := app.FindCollectionByNameOrId("mm_projects")
		if err != nil {
			return err
		}
		for _, name := range []string{"hidden", "manual_hidden", "added_by", "legacy_meta"} {
			projects.Fields.RemoveByName(name)
		}
		return app.Save(projects)
	}, "zzz_projects_ops.go")
}
