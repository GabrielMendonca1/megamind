package megamind

import (
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// A client stays out of the pending pool once it has issued a device, even
// after the grant expires. A live code also protects an approved exchange.
const omniOAuthNeverIssued = `NOT EXISTS (SELECT 1 FROM mm_devices d WHERE d.oauth_client = mm_oauth_clients.id)`

func omniOAuthMakePendingRoom(tx core.App, now time.Time) error {
	pending := dbx.NewExp(omniOAuthNeverIssued+`
		AND NOT EXISTS (SELECT 1 FROM mm_oauth_codes c WHERE c.client = mm_oauth_clients.id AND c.expires_at > {:now})`,
		dbx.Params{"now": omniDate(now)})
	count, err := tx.CountRecords("mm_oauth_clients", pending)
	if err != nil || count < omniOAuthPendingLimit {
		return err
	}
	// Evict any excess from before the cap was introduced as well as the slot
	// for this request. Counting, eviction and registration share a transaction.
	var oldest []*core.Record
	if err := tx.RecordQuery("mm_oauth_clients").AndWhere(pending).
		OrderBy("last_used_at", "id").Limit(count - omniOAuthPendingLimit + 1).All(&oldest); err != nil {
		return err
	}
	return deleteOAuthClients(tx, oldest)
}

func deleteOAuthClients(tx core.App, clients []*core.Record) error {
	for _, client := range clients {
		if err := tx.Delete(client); err != nil {
			return err
		}
	}
	return nil
}

func omniOAuthTouchClient(tx core.App, id string, now time.Time) error {
	result, err := tx.DB().Update("mm_oauth_clients", dbx.Params{"last_used_at": omniDate(now)}, dbx.HashExp{"id": id}).Execute()
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count != 1 {
		return errOmniOAuthGrant
	}
	return nil
}

func omniOAuthCleanup(app core.App) error {
	now := time.Now()
	return app.RunInTransaction(func(tx core.App) error {
		current := omniDate(now)
		for _, collection := range []string{"mm_oauth_codes", "mm_oauth_refresh"} {
			if _, err := tx.DB().Delete(collection, dbx.NewExp("expires_at <= {:now}", dbx.Params{"now": current})).Execute(); err != nil {
				return err
			}
		}
		// Keep clients with a pending code, live access token (even without
		// refresh support), or a usable refresh on a non-revoked device.
		var stale []*core.Record
		err := tx.RecordQuery("mm_oauth_clients").AndWhere(dbx.NewExp(`
			(last_used_at < {:cutoff} OR (last_used_at <= {:pendingCutoff} AND `+omniOAuthNeverIssued+`))
			AND NOT EXISTS (SELECT 1 FROM mm_oauth_codes c WHERE c.client = mm_oauth_clients.id)
			AND NOT EXISTS (SELECT 1 FROM mm_devices d
				WHERE d.oauth_client = mm_oauth_clients.id AND d.source = 'oauth' AND d.revoked_at = ''
				AND d.owner != '' AND d.expires_at > {:now})
			AND NOT EXISTS (SELECT 1 FROM mm_oauth_refresh r JOIN mm_devices d ON d.id = r.device
				WHERE r.client = mm_oauth_clients.id AND d.oauth_client = r.client AND r.used_at = ''
				AND d.source = 'oauth' AND d.revoked_at = '' AND d.owner != '')`,
			dbx.Params{"now": current, "cutoff": omniDate(now.Add(-24 * time.Hour)), "pendingCutoff": omniDate(now.Add(-time.Hour))})).All(&stale)
		if err != nil {
			return err
		}
		return deleteOAuthClients(tx, stale)
	})
}
