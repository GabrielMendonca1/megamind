package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
	"strings"
)

func init() {
	m.Register(func(app core.App) error {
		if err := omniV7AgentSchema(app); err != nil {
			return err
		}
		c, err := app.FindCollectionByNameOrId("mm_chat_wakes")
		if err != nil {
			return err
		}
		for _, key := range []string{"session", "recipient"} {
			c.AddIndex("idx_mm_chat_wakes_"+key+"_pending", false, key+", created, id", "acked_at = ''")
			c.AddIndex("idx_mm_chat_wakes_"+key+"_handled", false, key+", handled_at DESC, id", "handled_at != ''")
		}
		if err = app.Save(c); err != nil {
			return err
		}
		for _, ddl := range []string{
			`CREATE TABLE IF NOT EXISTS mm_v7_cutover (id INTEGER PRIMARY KEY CHECK (id = 1))`,
			`CREATE TABLE IF NOT EXISTS mm_inbox_intake (
    recipient TEXT NOT NULL, kind TEXT NOT NULL, item TEXT NOT NULL, version INTEGER NOT NULL,
    session TEXT NOT NULL, device TEXT NOT NULL, generation INTEGER NOT NULL,
    expires_at TEXT NOT NULL, state TEXT NOT NULL CHECK (state IN ('reserved','committed','fenced')),
    PRIMARY KEY (recipient,kind,item,version)
   ) WITHOUT ROWID`,
		} {
			if _, err := app.DB().NewQuery(ddl).Execute(); err != nil {
				return err
			}
		}
		return nil
	}, nil)
}

func omniV7AgentSchema(app core.App) error {
	a, err := app.FindCollectionByNameOrId("mm_agents")
	if err != nil {
		return err
	}
	changed := false
	for _, field := range []core.Field{&core.TextField{Name: "agent_protocol", Max: 8}, &core.TextField{Name: "repo_key", Max: 300}, &core.BoolField{Name: "hidden"}, &core.TextField{Name: "active_task", Max: 15}} {
		if a.Fields.GetByName(field.GetName()) == nil {
			a.Fields.Add(field)
			changed = true
		}
	}
	if a.GetIndex("idx_mm_agents_owner_session") == "" {
		a.AddIndex("idx_mm_agents_owner_session", false, "owner, session_id", "")
		changed = true
	}
	const restriction = "(hidden = false || owner = @request.auth.id)"
	for _, target := range []**string{&a.ListRule, &a.ViewRule} {
		if *target != nil && !strings.Contains(**target, restriction) {
			rule := "(" + **target + ") && " + restriction
			*target = &rule
			changed = true
		}
	}
	if changed {
		return app.Save(a)
	}
	return nil
}
