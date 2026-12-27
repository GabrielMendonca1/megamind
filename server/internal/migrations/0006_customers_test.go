//go:build testing

package migrations_test

import (
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

// A company from before customers gets the table when it opens.
func TestCustomersOnAnOlderCompany(t *testing.T) {
	dir := t.TempDir()
	settings := megamind.Settings{Slug: "omni", Name: "Omni", URL: "https://mainframe.example"}
	c, err := megamind.Open(dir, settings)
	require.NoError(t, err)
	for _, q := range []string{"DROP TABLE customers", "DELETE FROM _migrations WHERE file = '0006_customers.go'"} {
		_, err = megamind.AppForTest(c).DB().NewQuery(q).Execute()
		require.NoError(t, err)
	}
	require.NoError(t, c.Close())
	c, err = megamind.Open(dir, settings)
	require.NoError(t, err)
	require.True(t, megamind.AppForTest(c).HasTable("customers"))
	require.NoError(t, c.Close())
}
