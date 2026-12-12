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
	// Interleave all address kinds so that the indexes must isolate one branch
	// without scanning and sorting the other branches.
	for _, table := range []string{"mm_requests", "mm_messages"} {
		fields, values := "", ""
		if table == "mm_requests" {
			fields, values = ",status", ",'sent'"
		}
		_, err := db.NewQuery(`WITH RECURSIVE rows(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM rows WHERE n < 6000)
   INSERT INTO ` + table + ` (id,request_id,to_kind,to_value,created,expires_at,acked_at` + fields + `)
   SELECT printf('%015d',n), printf('fixture-%d',n), CASE n % 3 WHEN 0 THEN 'actor' WHEN 1 THEN 'device' ELSE 'session' END,
    printf('address-%d',n % 77), datetime('2025-01-01',printf('+%d seconds',n)), '2099-01-01',''` + values + ` FROM rows`).Execute()
		require.NoError(t, err)
	}
	_, err := db.NewQuery(`WITH RECURSIVE rows(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM rows WHERE n < 4000)
  INSERT INTO mm_agents (id,session_id,owner,closed,last_seen)
  SELECT printf('%015d',n),printf('session-%d',n),printf('owner-%d',n % 40),false,
   datetime('2025-01-01',printf('+%d seconds',n)) FROM rows`).Execute()
	require.NoError(t, err)
	_, err = db.NewQuery(`WITH RECURSIVE rows(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM rows WHERE n < 6000)
 INSERT INTO mm_chat_wakes (id,session,recipient,explicit,digest,acked_at,handled_at,created)
 SELECT printf('%015d',n),printf('session-%d',n % 4000+1), CASE WHEN n % 2 = 0 THEN '' ELSE printf('owner-%d',n % 40) END,
 false,false,CASE WHEN n % 5 = 0 THEN '2025-01-01' ELSE '' END,CASE WHEN n % 5 = 0 THEN '2025-01-01' ELSE '' END,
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
	for _, table := range []string{"mm_requests", "mm_messages"} {
		extra := ""
		if table == "mm_requests" {
			extra = " AND status = 'sent'"
		}
		for _, kind := range []string{"actor", "session", "device"} {
			project := ""
			if kind == "device" {
				project = " AND (project = '' OR project = 'test')"
			}
			plan("SELECT * FROM "+table+" WHERE acked_at = '' AND expires_at > '2026-01-01' AND to_value = {:value} AND to_kind = '"+kind+"'"+extra+project+" ORDER BY created LIMIT 50", "idx_"+table+"_pending_"+kind, dbx.Params{"value": "address-1"})
		}
	}
	plan(`SELECT * FROM mm_chat_wakes WHERE recipient = {:owner} AND acked_at = '' ORDER BY created,id LIMIT 50`,
		"idx_mm_chat_wakes_recipient_pending", dbx.Params{"owner": "owner-1"})
	plan(`SELECT * FROM mm_chat_wakes WHERE session = {:session} AND handled_at != '' ORDER BY handled_at DESC,id LIMIT 50`,
		"idx_mm_chat_wakes_session_handled", dbx.Params{"session": "session-1"})
	var history []struct {
		Detail string `db:"detail"`
	}
	require.NoError(t, db.NewQuery(`EXPLAIN QUERY PLAN SELECT * FROM mm_chat_wakes
 WHERE recipient = '' AND explicit = false AND digest = false AND acked_at = ''
 AND session IN (SELECT session_id FROM mm_agents WHERE owner = {:owner}) ORDER BY created,id LIMIT 50`).
		Bind(dbx.Params{"owner": "owner-1"}).All(&history))
	var details []string
	for _, row := range history {
		details = append(details, row.Detail)
	}
	require.Contains(t, strings.Join(details, "; "), "idx_mm_agents_owner_session")
	require.Contains(t, strings.Join(details, "; "), "SEARCH mm_chat_wakes USING INDEX")

}
