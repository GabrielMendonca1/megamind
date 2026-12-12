package megamind

import (
	"errors"
	"fmt"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// omniSmokeOAuthClientID names the OAuth client the production smoke uses to
// stand in for a connector such as Duet. Only the server CLI (root on the
// hub host) mints its tokens; they are short-lived and carry the owner's
// normal MCP permissions, exactly like a consented connector.
const omniSmokeOAuthClientID = "megamind-smoke"

const omniSmokeOAuthTTL = 15 * time.Minute

// omniSmokeOAuthToken creates an OAuth device for ownerEmail under the smoke
// client and returns its access token (no refresh).
func omniSmokeOAuthToken(tx core.App, ownerEmail string) (string, error) {
	urls, err := omniOAuthEndpoints()
	if err != nil || urls.resource == "" {
		return "", errors.New("OAuth is not configured on this hub (PUBLIC_URL)")
	}
	user, err := tx.FindAuthRecordByEmail("users", ownerEmail)
	if err != nil {
		return "", fmt.Errorf("no user %s", ownerEmail)
	}
	if _, f := omniCurrentUser(tx, user.Id); f != nil {
		return "", fmt.Errorf("user %s is not active", ownerEmail)
	}
	client, err := tx.FindFirstRecordByFilter("mm_oauth_clients", "client_id = {:id}", dbx.Params{"id": omniSmokeOAuthClientID})
	if err != nil {
		col, cerr := tx.FindCollectionByNameOrId("mm_oauth_clients")
		if cerr != nil {
			return "", cerr
		}
		client = core.NewRecord(col)
		client.Set("client_id", omniSmokeOAuthClientID)
		client.Set("client_name", "Megamind smoke")
		client.Set("redirect_uris", []string{"http://127.0.0.1/smoke"})
		client.Set("allow_refresh", false)
		client.Set("registered_at", time.Now())
		client.Set("last_used_at", time.Now())
		if err := tx.Save(client); err != nil {
			return "", err
		}
	}
	col, err := tx.FindCollectionByNameOrId("mm_devices")
	if err != nil {
		return "", err
	}
	now := time.Now()
	device := core.NewRecord(col)
	device.Set("created_at", now)
	device.Set("owner", user.Id)
	device.Set("label", "OAuth connector: Megamind smoke")
	device.Set("source", "oauth")
	device.Set("oauth_audience", urls.resource)
	device.Set("oauth_client", client.Id)
	tokens, err := omniOAuthIssue(tx, client, device, urls.resource, now, time.Time{})
	if err != nil {
		return "", err
	}
	device.Set("expires_at", now.Add(omniSmokeOAuthTTL))
	if err := tx.Save(device); err != nil {
		return "", err
	}
	return tokens.Access, nil
}

// omniSmokeOAuthRevoke revokes every device of the smoke client.
func omniSmokeOAuthRevoke(tx core.App) error {
	client, err := tx.FindFirstRecordByFilter("mm_oauth_clients", "client_id = {:id}", dbx.Params{"id": omniSmokeOAuthClientID})
	if err != nil {
		return nil
	}
	_, err = tx.DB().NewQuery(`UPDATE mm_devices SET revoked_at = {:now} WHERE oauth_client = {:c} AND (revoked_at IS NULL OR revoked_at = '')`).
		Bind(dbx.Params{"now": time.Now().UTC().Format("2006-01-02 15:04:05.000Z"), "c": client.Id}).Execute()
	return err
}
