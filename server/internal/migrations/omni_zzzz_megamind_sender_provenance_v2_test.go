//go:build testing

package migrations

import (
	"slices"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestOmniSenderProvenanceMigration(t *testing.T) {
	const filename = "omni_zzzz_megamind_sender_provenance_v2.go"
	registered := core.AppMigrations.Items()
	index := slices.IndexFunc(registered, func(m *core.Migration) bool { return m.File == filename })
	require.NotEqual(t, -1, index, "migration %s must be registered", filename)
	migration := registered[index]

	app := core.NewBaseApp(core.BaseAppConfig{DataDir: t.TempDir()})
	require.NoError(t, app.Bootstrap())
	t.Cleanup(func() { require.NoError(t, app.ResetBootstrapState()) })
	require.NoError(t, app.RunSystemMigrations())

	fields := map[string][]string{
		"mm_chat_messages": {"from_via", "from_owner_id"},
		"mm_messages":      {"from_via"},
		"mm_requests":      {"from_via", "reply_from_via", "reply_from_owner_id", "result_via", "result_owner_id"},
		"mm_handoffs":      {"from_via"},
	}
	wantUpdates := map[string]int{}
	var recordID string
	for name := range fields {
		col := core.NewBaseCollection(name)
		if name == "mm_requests" {
			col.Fields.Add(
				&core.TextField{Name: "body"},
				&core.TextField{Name: "result"},
				&core.SelectField{Name: "from_via", MaxSelect: 1, Values: []string{"oauth", "device"}},
			)
			col.AddIndex("idx_mm_requests_body", false, "body", "")
		}
		require.NoError(t, app.Save(col))
		if name == "mm_requests" {
			r := core.NewRecord(col)
			r.Set("body", "existing question")
			r.Set("result", "existing answer")
			r.Set("from_via", "oauth")
			require.NoError(t, app.Save(r))
			recordID = r.Id
		}
		wantUpdates[name] = 1
	}
	updates := map[string]int{}
	app.OnCollectionUpdate().BindFunc(func(e *core.CollectionEvent) error {
		updates[e.Collection.Name]++
		return e.Next()
	})

	for _, up := range []bool{true, false} {
		apply := migration.Up
		if !up {
			apply = migration.Down
		}
		require.NoError(t, app.RunInTransaction(apply))
		require.Equal(t, wantUpdates, updates, "up=%t", up)
		for name, names := range fields {
			col, err := app.FindCollectionByNameOrId(name)
			require.NoError(t, err)
			for _, field := range names {
				require.Equal(t, up, col.Fields.GetByName(field) != nil, "%s.%s", name, field)
			}
		}
		r, err := app.FindRecordById("mm_requests", recordID)
		require.NoError(t, err)
		require.Equal(t, "existing question", r.GetString("body"))
		require.Equal(t, "existing answer", r.GetString("result"))
		require.NotEmpty(t, r.Collection().GetIndex("idx_mm_requests_body"))
		if up {
			require.Equal(t, "oauth", r.GetString("from_via"))
			require.Empty(t, r.GetString("result_via")) // no backfill
		}
		clear(updates)
		require.NoError(t, app.RunInTransaction(apply))
		require.Empty(t, updates, "second run with up=%t", up)
	}
}
