//go:build testing

package migrations_test

import (
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// Companies from before the baseline ran files 0002 to 0004, and PocketBase
// never runs a name twice: teams must be a name none of them has.
func TestTeamsOnAnOlderCompany(t *testing.T) {
	dir := t.TempDir()
	settings := megamind.Settings{Slug: "omni", Name: "Omni", URL: "https://mainframe.example"}
	c, err := megamind.Open(dir, settings)
	require.NoError(t, err)
	app := megamind.AppForTest(c)
	require.True(t, app.HasTable("teams"), "a new company")
	for _, q := range []string{"DROP TABLE teams", "DELETE FROM _migrations WHERE file = '0005_teams.go'"} {
		_, err = app.DB().NewQuery(q).Execute()
		require.NoError(t, err)
	}
	for i, file := range []string{"0002_items.go", "0002_private_room_repair.go", "0003_one_server.go", "0004_no_broker.go"} {
		_, err = app.DB().NewQuery("INSERT INTO _migrations (file, applied) VALUES ({:f}, {:n})").Bind(dbx.Params{"f": file, "n": i + 1}).Execute()
		require.NoError(t, err)
	}
	require.NoError(t, c.Close())

	c, err = megamind.Open(dir, settings)
	require.NoError(t, err)
	require.True(t, megamind.AppForTest(c).HasTable("teams"), "a company that ran 0002 to 0004")
	require.NoError(t, c.Close())
}
