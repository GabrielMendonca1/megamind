//go:build testing

package megamind_test

import (
	"strings"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

func TestOmniInboxQueryPlans(t *testing.T) {
	a := newOmniTestAPI(t)
	db := a.app.DB()
	// Interleave all address kinds so that the indexes must isolate one
	// address without scanning and sorting the others.
	_, err := db.NewQuery(`WITH RECURSIVE rows(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM rows WHERE n < 6000)
   INSERT INTO items (id,kind,client_id,to_person,to_session,to_device,created,expires_at,state)
   SELECT printf('%015d',n), CASE n % 2 WHEN 0 THEN 'ask' ELSE 'message' END, printf('fixture-%d',n), printf('owner-%d',n % 40),
    CASE n % 3 WHEN 2 THEN printf('address-%d',n % 77) ELSE '' END, CASE n % 3 WHEN 1 THEN printf('address-%d',n % 77) ELSE '' END,
    datetime('2025-01-01',printf('+%d seconds',n)), '2099-01-01', CASE n % 2 WHEN 0 THEN 'open' ELSE '' END FROM rows`).Execute()
	require.NoError(t, err)
	_, err = db.NewQuery(`INSERT INTO receipts (item,person,session,read_at) SELECT id,to_person,to_session,CASE WHEN rowid % 5 = 0 THEN '2025-01-01' ELSE '' END FROM items`).Execute()
	require.NoError(t, err)
	_, err = db.NewQuery(`WITH RECURSIVE rows(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM rows WHERE n < 4000)
  INSERT INTO mm_agents (id,session_id,owner,closed,last_seen)
  SELECT printf('%015d',n),printf('session-%d',n),printf('owner-%d',n % 40),false,
   datetime('2025-01-01',printf('+%d seconds',n)) FROM rows`).Execute()
	require.NoError(t, err)
	_, err = db.NewQuery("ANALYZE").Execute()
	require.NoError(t, err)
	plan := func(query, index string, params dbx.Params) {
		var rows []struct {
			Detail string `db:"detail"`
		}
		require.NoError(t, db.NewQuery("EXPLAIN QUERY PLAN "+query).Bind(params).All(&rows))
		var parts []string
		for _, row := range rows {
			parts = append(parts, row.Detail)
		}
		details := strings.Join(parts, "; ")
		require.Contains(t, details, index)
		require.NotContains(t, details, "TEMP B-TREE")
	}
	plan(`SELECT * FROM mm_agents WHERE owner = {:owner} AND closed = false AND last_seen >= {:since} ORDER BY last_seen DESC,id`,
		"idx_mm_agents_owner_presence", dbx.Params{"owner": "owner-1", "since": "2025-01-01"})
	plan(`SELECT * FROM items WHERE to_session = {:value} ORDER BY created LIMIT 50`, "idx_items_to_session", dbx.Params{"value": "address-1"})
	plan(`SELECT * FROM items WHERE to_device = {:value} AND to_session = '' ORDER BY created LIMIT 50`, "idx_items_to_device", dbx.Params{"value": "address-1"})
	plan(`SELECT * FROM items WHERE to_person = {:value} ORDER BY created LIMIT 50`, "idx_items_to_person", dbx.Params{"value": "owner-1"})
	plan(`SELECT item FROM receipts WHERE person = {:owner} AND read_at = ''`, "idx_receipts_unread", dbx.Params{"owner": "owner-1"})

}
