package migrations

import (
	"strings"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
	"github.com/pocketbase/pocketbase/tools/types"
)

func init() {
	m.Register(func(app core.App) error {
		col, err := app.FindCollectionByNameOrId("provider_keys")
		if err != nil {
			return nil
		}
		kept := make([]string, 0, len(col.Indexes))
		for _, idx := range col.Indexes {
			if !strings.Contains(idx, "idx_provider_keys_provider") {
				kept = append(kept, idx)
			}
		}
		col.Indexes = types.JSONArray[string](kept)
		if col.Fields.GetByName("label") == nil {
			col.Fields.Add(&core.TextField{Name: "label"})
		}
		if col.Fields.GetByName("project") == nil {
			col.Fields.Add(&core.TextField{Name: "project"})
		}
		if col.Fields.GetByName("owner") == nil {
			col.Fields.Add(&core.TextField{Name: "owner"})
		}
		return app.Save(col)
	}, nil)
}
