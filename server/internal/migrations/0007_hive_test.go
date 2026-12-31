//go:build testing

package migrations_test

import (
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

// A company that has teams already keeps them, as teams of the ordinary kind.
func TestHiveOnAnOlderCompany(t *testing.T) {
	dir := t.TempDir()
	settings := megamind.Settings{Slug: "omni", Name: "Omni", URL: "https://mainframe.example"}
	c, err := megamind.Open(dir, settings)
	require.NoError(t, err)
	for _, q := range []string{
		"DROP TABLE signals", "DROP TABLE land_rules", "DROP TABLE person_prefs", "DROP TABLE outside_sessions", "ALTER TABLE teams DROP COLUMN kind", "DELETE FROM _migrations WHERE file = '0007_hive.go'",
		"INSERT INTO teams (name, job, owner, device, model, created, updated) VALUES ('lead', 'Lead', 'x', 'y', 'a/b', '2025', '2025')",
	} {
		_, err = megamind.AppForTest(c).DB().NewQuery(q).Execute()
		require.NoError(t, err, q)
	}
	require.NoError(t, c.Close())

	c, err = megamind.Open(dir, settings)
	require.NoError(t, err)
	var kind string
	require.NoError(t, megamind.AppForTest(c).DB().NewQuery("SELECT kind || name FROM teams").Row(&kind))
	require.Equal(t, "lead", kind)
	for _, table := range []string{"signals", "land_rules", "person_prefs", "outside_sessions"} {
		require.True(t, megamind.AppForTest(c).HasTable(table), table)
	}
	require.NoError(t, c.Close())
}
