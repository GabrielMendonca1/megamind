//go:build testing

package migrations

import (
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestOptionalSessionProjectDownClosesUnscopedRows(t *testing.T) {
	app := core.NewBaseApp(core.BaseAppConfig{DataDir: t.TempDir()})
	require.NoError(t, app.Bootstrap())
	t.Cleanup(func() { require.NoError(t, app.ResetBootstrapState()) })
	require.NoError(t, app.RunSystemMigrations())
	c := core.NewBaseCollection("mm_agents")
	c.Fields.Add(&core.TextField{Name: "project", Required: true}, &core.BoolField{Name: "closed"})
	require.NoError(t, app.Save(c))
	var list core.MigrationsList
	for _, m := range core.AppMigrations.Items() {
		if m.File == "zzzzzzzzzzzzzzz_session_optional_project.go" {
			list.Add(m)
		}
	}
	require.Len(t, list.Items(), 1)
	runner := core.NewMigrationsRunner(app, list)
	_, err := runner.Up()
	require.NoError(t, err)
	c, err = app.FindCollectionByNameOrId(c.Id)
	require.NoError(t, err)
	require.False(t, c.Fields.GetByName("project").(*core.TextField).Required)
	unscoped := core.NewRecord(c)
	require.NoError(t, app.Save(unscoped))
	scoped := core.NewRecord(c)
	scoped.Set("project", "mainframe")
	require.NoError(t, app.Save(scoped))
	_, err = runner.Down(1)
	require.NoError(t, err)
	c, err = app.FindCollectionByNameOrId(c.Id)
	require.NoError(t, err)
	require.True(t, c.Fields.GetByName("project").(*core.TextField).Required)
	unscoped, err = app.FindRecordById(c.Id, unscoped.Id)
	require.NoError(t, err)
	require.True(t, unscoped.GetBool("closed"))
	require.Empty(t, unscoped.GetString("project"))
	scoped, err = app.FindRecordById(c.Id, scoped.Id)
	require.NoError(t, err)
	require.False(t, scoped.GetBool("closed"))
}
