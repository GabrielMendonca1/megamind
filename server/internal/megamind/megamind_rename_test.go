//go:build testing

package megamind_test

import (
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestMegamindCollectionRename(t *testing.T) {
	for _, prefix := range []string{"arca_", "omni_"} {
		t.Run(prefix, func(t *testing.T) {
			a := newOmniTestAPI(t)
			collections, err := a.app.FindAllCollections()
			require.NoError(t, err)
			ids := map[string]string{}
			imports := []map[string]any{}
			recordIDs := []string{}
			for _, c := range collections {
				if !strings.HasPrefix(c.Name, "mm_") {
					continue
				}
				ids[c.Name] = c.Id
				name := strings.Replace(c.Name, "mm_", prefix, 1)
				indexes := append([]string{}, c.Indexes...)
				for i := range indexes {
					indexes[i] = strings.ReplaceAll(indexes[i], "mm_", prefix)
				}
				data := map[string]any{"id": c.Id, "name": name, "indexes": indexes}
				for key, rule := range map[string]*string{"listRule": c.ListRule, "viewRule": c.ViewRule, "createRule": c.CreateRule, "updateRule": c.UpdateRule, "deleteRule": c.DeleteRule} {
					if rule != nil {
						data[key] = strings.ReplaceAll(*rule, "mm_", prefix)
					}
				}
				if c.Name == "mm_agents" {
					rule := `@collection.` + prefix + `projects.key ?= project`
					for _, key := range []string{"listRule", "viewRule", "createRule", "updateRule", "deleteRule"} {
						data[key] = rule
					}
				}
				imports = append(imports, data)
			}
			require.NoError(t, a.app.ImportCollections(imports, false))
			messages, err := a.app.FindCollectionByNameOrId(prefix + "chat_messages")
			require.NoError(t, err)
			for _, channel := range []string{"arca", "omni", "dm:alice:bob"} {
				record := core.NewRecord(messages)
				record.Set("channel", channel)
				record.Set("author_kind", "human")
				record.Set("author", a.user.Id)
				record.Set("body", "preserved")
				record.Set("expires_at", time.Now().Add(time.Hour))
				require.NoError(t, a.app.Save(record))
				recordIDs = append(recordIDs, record.Id)
			}
			if prefix == "arca_" {
				_, err = a.app.DB().NewQuery(`UPDATE _migrations SET file = 'arca_devices.go' WHERE file = 'omni_devices.go'`).Execute()
				require.NoError(t, err)
			}
			_, err = a.app.DB().NewQuery(`DELETE FROM _migrations WHERE file = '0_megamind_rename.go'`).Execute()
			require.NoError(t, err)
			applied, err := core.NewMigrationsRunner(a.app, core.AppMigrations).Up()
			require.NoError(t, err)
			require.Equal(t, []string{"0_megamind_rename.go"}, applied)
			for range 2 {
				omniRunMigration(t, a, "0_megamind_rename.go")
				for name, id := range ids {
					c, err := a.app.FindCollectionByNameOrId(name)
					require.NoError(t, err)
					require.Equal(t, id, c.Id)
					for _, index := range c.Indexes {
						require.NotContains(t, index, "idx_"+prefix)
					}
				}
				agents, err := a.app.FindCollectionByNameOrId("mm_agents")
				require.NoError(t, err)
				for _, rule := range []*string{agents.ListRule, agents.ViewRule, agents.CreateRule, agents.UpdateRule, agents.DeleteRule} {
					require.Equal(t, `@collection.mm_projects.key ?= project`, *rule)
				}
				records, err := a.app.FindAllRecords("mm_chat_messages")
				require.NoError(t, err)
				channels := []string{}
				actualIDs := []string{}
				for _, r := range records {
					channels = append(channels, r.GetString("channel"))
					actualIDs = append(actualIDs, r.Id)
				}
				require.ElementsMatch(t, []string{"arca", "omni", "dm:alice:bob"}, channels)
				require.ElementsMatch(t, recordIDs, actualIDs)
				var history struct{ Count int }
				require.NoError(t, a.app.DB().NewQuery(`SELECT count(*) AS count FROM _migrations WHERE file = 'omni_devices.go'`).One(&history))
				require.Equal(t, 1, history.Count)
			}
		})
	}
}

func TestMegamindUnprefixedTelemetryRename(t *testing.T) {
	a := newOmniTestAPI(t)
	c, err := a.app.FindCollectionByNameOrId("mm_app_telemetry_events")
	require.NoError(t, err)
	id := c.Id
	c.Name = "app_telemetry_events"
	require.NoError(t, a.app.Save(c))
	omniRunMigration(t, a, "0_megamind_rename.go")
	c, err = a.app.FindCollectionByNameOrId("mm_app_telemetry_events")
	require.NoError(t, err)
	require.Equal(t, id, c.Id)
}
