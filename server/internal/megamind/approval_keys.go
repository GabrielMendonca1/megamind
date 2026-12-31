package megamind

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// A computer's credential cannot approve: the person's Agents have it too. What
// can is a key in the computer's security chip, which signs only after the
// person's fingerprint or password. The person lets a key in once, signed in with
// a browser.

func approvalKey(raw string) (*ecdsa.PublicKey, bool) {
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(b) != 65 {
		return nil, false
	}
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), b)
	return key, err == nil
}

// approvalKeyCode is what the terminal and the page both show of a key.
func approvalKeyCode(raw string) string {
	if raw == "" {
		return ""
	}
	sum := strings.ToUpper(fmt.Sprintf("%x", sha256.Sum256([]byte(raw))))
	return sum[:4] + "-" + sum[4:8] + "-" + sum[8:12]
}

// approvalKeyOf is the key of a computer while it is still this person's, or "".
func approvalKeyOf(app core.App, device, person string) (key string, err error) {
	err = app.DB().NewQuery("SELECT key FROM approval_keys WHERE device = {:d} AND person = {:p}").Bind(dbx.Params{"d": device, "p": person}).Row(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

// approvalKeyDevice is the active computer of user that a key is asked for.
func approvalKeyDevice(app core.App, user *core.Record, id, key string) (*core.Record, *omniFailure) {
	if _, ok := approvalKey(key); !ok {
		return nil, omniFail("invalid_request")
	}
	r, err := app.FindRecordById("mm_devices", id)
	if err != nil || r.GetString("owner") != user.Id || r.GetString("source") == "oauth" || omniDeviceStatus(r) != "active" {
		return nil, &omniFailure{Code: "not_found", Message: "This is no computer of yours in this company."}
	}
	return r, nil
}

func approvalKeyTrust(tx core.App, user *core.Record, device, key string, now time.Time) *omniFailure {
	if _, f := approvalKeyDevice(tx, user, device, key); f != nil {
		return f
	}
	if _, err := tx.DB().NewQuery(`INSERT INTO approval_keys (device, person, key, created) VALUES ({:d}, {:p}, {:k}, {:now})
 ON CONFLICT (device) DO UPDATE SET person = excluded.person, key = excluded.key, created = excluded.created`).
		Bind(dbx.Params{"d": device, "p": user.Id, "k": key, "now": omniDate(now)}).Execute(); err != nil {
		return omniFail("upstream_unavailable")
	}
	return nil
}

// approvalMessage is what the chip signs for one yes.
func approvalMessage(company, device, id, digest string) []byte {
	return []byte("megamind approval v1\n" + company + "\n" + device + "\n" + id + "\n" + digest)
}

// approvalSigned: the key of this computer signed message, so its person was asked.
func approvalSigned(s omniScope, message []byte, signature string) *omniFailure {
	raw, err := approvalKeyOf(s.app, s.device.Id, s.user.Id)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	key, ok := approvalKey(raw)
	if !ok {
		return &omniFailure{Code: "forbidden", Message: "This computer may not approve yet.", Hint: "Run mm approve setup."}
	}
	sig, err := base64.StdEncoding.DecodeString(signature)
	sum := sha256.Sum256(message)
	if err != nil || !ecdsa.VerifyASN1(key, sum[:], sig) {
		return &omniFailure{Code: "forbidden", Message: "The confirmation does not match this request.", Hint: "Run mm approve setup if this computer was set up again."}
	}
	return nil
}

// personApprove takes the person's decision from their terminal. A no needs no
// proof: it only ever stops something.
func personApprove(e *core.RequestEvent, s omniScope) error {
	var in struct {
		Digest    string `json:"digest"`
		Approve   bool   `json:"approve"`
		Signature string `json:"signature"`
	}
	id := e.Request.PathValue("id")
	if omniDecode(e, &in) != nil || !omniRecordID.MatchString(id) {
		return omniError(e, "invalid_request")
	}
	err := s.app.RunInTransaction(func(tx core.App) error {
		if in.Approve {
			signer := omniScope{app: tx, user: s.user, device: s.device}
			if f := approvalSigned(signer, approvalMessage(Tenant(tx), s.device.Id, id, in.Digest), in.Signature); f != nil {
				return f
			}
		}
		if f := approvalDecide(tx, s.user, id, in.Digest, in.Approve, time.Now()); f != nil {
			return f
		}
		return nil
	})
	if err != nil {
		f := omniFail("upstream_unavailable")
		_ = errors.As(err, &f)
		return omniWriteError(e, f)
	}
	return e.JSON(200, map[string]any{"ok": true})
}
