//go:build testing

package migrations

import (
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestOmniMappedHistoryMigration(t *testing.T) {
	app := core.NewBaseApp(core.BaseAppConfig{DataDir: t.TempDir()})
	require.NoError(t, app.Bootstrap())
	t.Cleanup(func() { require.NoError(t, app.ResetBootstrapState()) })
	require.NoError(t, app.RunSystemMigrations())
	for _, table := range []string{"mm_chat_messages", "mm_messages", "mm_requests"} {
		c := core.NewBaseCollection(table)
		c.Fields.Add(&core.AutodateField{Name: "created", OnCreate: true}, &core.TextField{Name: "room_id"}, &core.TextField{Name: "thread_id"})
		for _, key := range []string{"room", "thread"} {
			c.AddIndex("idx_"+table+"_"+key+"_history", false, key+"_id,created,id", "")
		}
		require.NoError(t, app.Save(c))
		require.NoError(t, app.Save(core.NewRecord(c)))
	}
	require.NoError(t, omniV7HistorySchema(app))
	require.NoError(t, omniV7HistorySchema(app)) // already migrated fixture
	for _, table := range []string{"mm_chat_messages", "mm_messages", "mm_requests"} {
		count, err := app.CountRecords(table)
		require.NoError(t, err)
		require.EqualValues(t, 1, count)
		c, err := app.FindCollectionByNameOrId(table)
		require.NoError(t, err)
		for _, key := range []string{"room", "thread"} {
			name := "idx_" + table + "_" + key + "_history"
			var indexed int
			err := app.DB().NewQuery("SELECT count(*) FROM sqlite_schema WHERE name = {:name} AND sql LIKE '%WHERE%' ").Bind(map[string]any{"name": name}).Row(&indexed)
			require.NoError(t, err)
			if table == "mm_chat_messages" || table == "mm_messages" && key == "thread" {
				require.Equal(t, 1, indexed, name)
				require.Contains(t, c.GetIndex(name), key+"_id != ''")
			} else {
				require.Empty(t, c.GetIndex(name))
			}
		}
	}
}
