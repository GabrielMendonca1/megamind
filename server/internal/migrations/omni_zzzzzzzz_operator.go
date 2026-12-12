package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		text := func(n string) *core.TextField { return &core.TextField{Name: n, Max: 200} }
		date := func(n string) *core.DateField { return &core.DateField{Name: n} }
		grants := core.NewBaseCollection("mm_operator_grants")
		grants.Fields.Add(text("actor"), text("oauth_client_id"), text("client_label"), text("created_via"), &core.JSONField{Name: "scopes", MaxSize: 256}, date("created"), date("expires_at"), date("revoked_at"))
		grants.AddIndex("idx_mm_operator_actor_client", true, "actor, oauth_client_id", "")
		audit := core.NewBaseCollection("mm_operator_audit")
		audit.Fields.Add(text("actor"), text("oauth_client_id"), text("via_session"), text("action"), text("target_session"), text("target_device"), text("command_id"), &core.BoolField{Name: "ok"}, text("error_code"), date("at"), &core.NumberField{Name: "size", OnlyInt: true})
		audit.AddIndex("idx_mm_operator_audit_at", false, "actor, at", "")
		commands := core.NewBaseCollection("mm_device_commands")
		commands.Fields.Add(text("actor"), text("oauth_client_id"), text("device"), text("kind"), text("session_id"), text("status"), &core.JSONField{Name: "args", MaxSize: 32768}, &core.JSONField{Name: "result", MaxSize: 70 << 10}, date("created"), date("expires_at"), date("available_at"), date("acked_at"), date("transcript_purge_at"))
		commands.AddIndex("idx_mm_device_commands_poll", false, "device, status, available_at", "")
		commands.AddIndex("idx_mm_device_commands_session", false, "session_id, expires_at", "")
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		agents.Fields.Add(&core.NumberField{Name: "pid", OnlyInt: true}, date("pid_birth"))
		if err := app.Save(agents); err != nil {
			return err
		}
		for _, c := range []*core.Collection{grants, audit, commands} {
			if err := app.Save(c); err != nil {
				return err
			}
		}
		_, err = app.DB().NewQuery(`CREATE TABLE mm_operator_uploads (id TEXT PRIMARY KEY, actor TEXT NOT NULL, client TEXT NOT NULL, name TEXT NOT NULL, mime TEXT NOT NULL, size INTEGER NOT NULL, sha256 TEXT NOT NULL, received INTEGER NOT NULL, complete INTEGER NOT NULL, expires_at TEXT NOT NULL);
        CREATE INDEX idx_mm_operator_uploads_actor ON mm_operator_uploads(actor, expires_at);
        CREATE INDEX idx_mm_operator_uploads_expiry ON mm_operator_uploads(expires_at);
        CREATE TABLE mm_operator_upload_chunks (upload TEXT NOT NULL, offset INTEGER NOT NULL, data BLOB NOT NULL, PRIMARY KEY(upload,offset)) WITHOUT ROWID;`).Execute()
		return err
	}, func(app core.App) error {
		if _, err := app.DB().NewQuery("DROP TABLE mm_operator_upload_chunks; DROP TABLE mm_operator_uploads;").Execute(); err != nil {
			return err
		}
		for _, n := range []string{"mm_device_commands", "mm_operator_audit", "mm_operator_grants"} {
			c, err := app.FindCollectionByNameOrId(n)
			if err != nil {
				return err
			}
			if err := app.Delete(c); err != nil {
				return err
			}
		}
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		agents.Fields.RemoveByName("pid")
		agents.Fields.RemoveByName("pid_birth")
		return app.Save(agents)
	})
}
