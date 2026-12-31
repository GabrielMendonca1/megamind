//go:build testing

package migrations_test

import (
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

// A hive that was on goes on, and looks as often as it did.
func TestHiveSettingsOnAnOlderCompany(t *testing.T) {
	dir := t.TempDir()
	settings := megamind.Settings{Slug: "omni", Name: "Omni", URL: "https://mainframe.example"}
	c, err := megamind.Open(dir, settings)
	require.NoError(t, err)
	for _, q := range []string{
		"DROP TABLE hive_states", "DROP TABLE used_signatures", "ALTER TABLE teams DROP COLUMN look_minutes", "DELETE FROM _migrations WHERE file = '0008_hive_v2.go'",
		"INSERT INTO teams (name, kind, job, owner, device, model, enabled, created, updated) VALUES ('hive', 'hive', 'Look', 'x', 'y', 'a/b', 1, '2025', '2025'), ('lead', '', 'Lead', 'x', 'y', 'a/b', 1, '2025', '2025')",
	} {
		_, err = megamind.AppForTest(c).DB().NewQuery(q).Execute()
		require.NoError(t, err, q)
	}
	require.NoError(t, c.Close())

	c, err = megamind.Open(dir, settings)
	require.NoError(t, err)
	var teams string
	require.NoError(t, megamind.AppForTest(c).DB().NewQuery("SELECT group_concat(name || enabled || ':' || look_minutes, ' ') FROM (SELECT * FROM teams ORDER BY name)").Row(&teams))
	require.Equal(t, "hive1:15 lead1:0", teams)
	require.NoError(t, c.Close())
}
