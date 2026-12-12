package migrations

import (
	"slices"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// MCP v8 surface (docs/directory-contract.md §8.2):
//   - mm_agents.harness gains "mcp": the implicit caller session of a client
//     that calls a v8 tool without session_id. It is never listed, addressed
//     by prefix or label, or chosen for inbox routing.
//   - mm_devices.operator_off: per-device opt-out of session control (open,
//     close, steer, transcript, attach) through a device credential.
//   - mm_board: append-only project board (claim, decision, blocker, done, note).
//   - mm_claims: area claims of a task (path prefix or glob, symbol), live
//     while the claiming session heartbeats.
func init() {
	m.Register(func(app core.App) error {
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		if field, ok := agents.Fields.GetByName("harness").(*core.SelectField); ok && !slices.Contains(field.Values, "mcp") {
			field.Values = append(slices.Clone(field.Values), "mcp")
			if err := app.Save(agents); err != nil {
				return err
			}
		}
		devices, err := app.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		if devices.Fields.GetByName("operator_off") == nil {
			devices.Fields.Add(&core.BoolField{Name: "operator_off"})
			if err := app.Save(devices); err != nil {
				return err
			}
		}
		text := func(n string, max int) *core.TextField { return &core.TextField{Name: n, Max: max} }
		date := func(n string) *core.DateField { return &core.DateField{Name: n} }
		board := core.NewBaseCollection("mm_board")
		board.Fields.Add(text("project", 64), text("task", 64), text("kind", 16), text("text", 8192),
			text("author_owner", 64), text("author_name", 200), text("author_session", 64), text("via", 16),
			&core.JSONField{Name: "refs", MaxSize: 4096}, date("at"))
		board.AddIndex("idx_mm_board_project_at", false, "project, at", "")
		claims := core.NewBaseCollection("mm_claims")
		claims.Fields.Add(text("project", 64), text("repo_key", 250), text("task", 64), text("session", 64),
			text("owner", 64), text("owner_name", 200), text("label", 200), text("area_kind", 16), text("area", 400),
			text("mode", 16), text("state", 16), date("created_at"), date("released_at"))
		claims.AddIndex("idx_mm_claims_project_state", false, "project, state", "")
		claims.AddIndex("idx_mm_claims_session", false, "session, state", "")
		for _, c := range []*core.Collection{board, claims} {
			if err := app.Save(c); err != nil {
				return err
			}
		}
		return nil
	}, func(app core.App) error {
		for _, n := range []string{"mm_claims", "mm_board"} {
			if c, err := app.FindCollectionByNameOrId(n); err == nil {
				if err := app.Delete(c); err != nil {
					return err
				}
			}
		}
		if devices, err := app.FindCollectionByNameOrId("mm_devices"); err == nil {
			devices.Fields.RemoveByName("operator_off")
			if err := app.Save(devices); err != nil {
				return err
			}
		}
		agents, err := app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return err
		}
		if field, ok := agents.Fields.GetByName("harness").(*core.SelectField); ok {
			field.Values = slices.DeleteFunc(slices.Clone(field.Values), func(v string) bool { return v == "mcp" })
			return app.Save(agents)
		}
		return nil
	})
}
