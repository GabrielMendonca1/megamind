package migrations

import (
	"strings"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(renameMegamindCollections, nil)
}

func renameMegamindCollections(app core.App) error {
	return app.RunInTransaction(func(tx core.App) error {
		collections, err := tx.FindAllCollections()
		if err != nil {
			return err
		}
		rename := strings.NewReplacer("arca_", "mm_", "omni_", "mm_").Replace
		imports := []map[string]any{}
		for _, collection := range collections {
			name := collection.Name
			if strings.HasPrefix(name, "arca_") || strings.HasPrefix(name, "omni_") {
				name = rename(name)
			} else if name == "app_telemetry_events" {
				name = "mm_app_telemetry_events"
			}
			indexes := append([]string{}, collection.Indexes...)
			changed := name != collection.Name
			for i, index := range indexes {
				indexes[i] = rename(index)
				changed = changed || indexes[i] != index
			}
			data := map[string]any{"id": collection.Id, "name": name, "indexes": indexes}
			for key, rule := range map[string]*string{
				"listRule": collection.ListRule, "viewRule": collection.ViewRule,
				"createRule": collection.CreateRule, "updateRule": collection.UpdateRule,
				"deleteRule": collection.DeleteRule,
			} {
				if rule != nil {
					updated := rename(*rule)
					data[key] = updated
					changed = changed || updated != *rule
				}
			}
			if changed {
				imports = append(imports, data)
			}
		}
		if len(imports) > 0 {
			if err := tx.ImportCollections(imports, false); err != nil {
				return err
			}
		}
		_, err = tx.DB().NewQuery(
			`UPDATE {{_migrations}} SET file = 'omni_' || substr(file, 6) WHERE file LIKE 'arca@_%' ESCAPE '@'`,
		).Execute()
		return err
	})
}
