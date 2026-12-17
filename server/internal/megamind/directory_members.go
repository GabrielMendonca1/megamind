package megamind

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"

	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
	"github.com/pocketbase/pocketbase/tools/security"
)

var directoryAccount = regexp.MustCompile(`^acc_[a-z2-7]{20}$`)

func directoryAccountLogin() bool { return os.Getenv("MEGAMIND_ACCOUNT_LOGIN") == "1" }
func directoryEnforced(app core.App) bool {
	var enforced int
	err := app.DB().NewQuery(`SELECT enforced FROM mm_directory_settings WHERE id=1`).Row(&enforced)
	return err == nil && enforced == 1
}
func directoryDisabled(app core.App) (bool, error) {
	var disabled int
	err := app.DB().NewQuery(`SELECT EXISTS(SELECT 1 FROM mm_directory_disabled WHERE id=1)`).Row(&disabled)
	return disabled != 0, err
}

func directoryDeregisterPath() string { return companyAPIPrefix() + "/directory/deregister" }

func directoryDisabledMiddleware(e *core.RequestEvent) error {
	if e.Request.Method == http.MethodPost && e.Request.URL.Path == directoryDeregisterPath() {
		return e.Next()
	}
	disabled, err := directoryDisabled(e.App)
	if err != nil {
		return directoryError(503, "upstream_unavailable", "Directory unavailable.").write(e)
	}
	if disabled {
		return directoryError(410, "hub_deregistered", "This hub is no longer in service.").write(e)
	}
	return e.Next()
}

func directoryGateEnabled(app core.App) bool {
	return os.Getenv("MEGAMIND_MEMBER_GATE") == "1" || directoryEnforced(app)
}
func directoryFeatures(app core.App) []string {
	features := []string{}
	if directoryAccountLogin() {
		features = append(features, "account_login")
	}
	if directoryGateEnabled(app) {
		features = append(features, "member_gate")
	}
	if directoryDevicePrefsEnabled() {
		features = append(features, "device_prefs")
	}
	if directoryInboxOpenEnabled() {
		features = append(features, directoryInboxOpenFeature)
	}
	if projectsV1() {
		features = append(features, "projects_v1")
	}
	if opsV1() {
		features = append(features, "ops_v1")
	}
	return features
}
func directoryFind(app core.App, field, value string) (*core.Record, error) {
	return app.FindFirstRecordByFilter("mm_members", field+" = {:value}", dbx.Params{"value": value})
}
func directoryCheckUser(app core.App, user string) *omniFailure {
	if !directoryGateEnabled(app) {
		return nil
	}
	member, err := directoryFind(app, "user", user)
	if err == nil {
		if member.GetString("state") == "active" {
			return nil
		}
		return omniFail("not_a_member")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return omniFail("upstream_unavailable")
	}
	var removed int
	if err := app.DB().NewQuery(`SELECT count(*) FROM mm_directory_removed_legacy WHERE user={:user}`).Bind(dbx.Params{"user": user}).Row(&removed); err != nil {
		return omniFail("upstream_unavailable")
	}
	cutover := strings.TrimSpace(os.Getenv("MEGAMIND_DIRECTORY_CUTOVER"))
	if removed == 0 && cutover == "" {
		return nil
	}
	when, err := time.Parse(time.RFC3339, cutover)
	if removed == 0 && err == nil && time.Now().Before(when) {
		return nil
	}
	return omniFail("not_a_member")
}
func directoryAdmin(app core.App, user *core.Record) bool {
	if directoryGateEnabled(app) || directoryAccountLogin() {
		member, err := directoryFind(app, "user", user.Id)
		if err == nil {
			return member.GetString("state") == "active" && member.GetString("role") == "owner"
		}
		if !errors.Is(err, sql.ErrNoRows) || directoryCheckUser(app, user.Id) != nil {
			return false
		}
	}
	return user.GetString("role") == "admin"
}

const directoryOK = `{"ok":true}`

type directoryReply struct {
	Status int    `db:"status"`
	Body   string `db:"body"`
}

func directoryJSON(status int, body any) directoryReply {
	data, _ := json.Marshal(body)
	return directoryReply{status, string(data)}
}
func directoryError(status int, code, message string) directoryReply {
	return directoryJSON(status, map[string]any{"error": &omniFailure{Code: code, Message: message}})
}

// The deployed directory control plane decodes the signed protocol's error
// as a string. Keep it until the control plane supports both formats.
func directorySignedError(status int, code, message string) directoryReply {
	return directoryJSON(status, map[string]string{"error": code, "message": message})
}

// directoryFeatureDisabled answers a route whose hub feature is off with an
// explicit code naming the flag, never a bare 404 that reads like a wrong URL.
func directoryFeatureDisabled(e *core.RequestEvent, feature, flag string) error {
	return directoryDisabledReply(feature, flag).write(e)
}

func directoryDisabledReply(feature, flag string) directoryReply {
	return directoryJSON(http.StatusNotImplemented, map[string]any{
		"error": &omniFailure{Code: "feature_disabled",
			Message: "This hub has " + feature + " turned off (" + flag + "=1 enables it).",
			Detail:  map[string]string{"feature": feature, "flag": flag}},
		"flag": flag, // legacy mm reads it at the top level
	})
}
func (r directoryReply) write(e *core.RequestEvent) error {
	return e.JSON(r.Status, json.RawMessage(r.Body))
}

type directoryMemberInput struct {
	Rev   int64  `json:"rev"`
	Email string `json:"email"`
	Name  string `json:"name"`
	Role  string `json:"role"`
	State string `json:"state"`
}
type directoryMemberView struct {
	Account string `json:"account"`
	Rev     int64  `json:"rev"`
	Role    string `json:"role"`
	State   string `json:"state"`
}

func directoryView(r *core.Record) directoryMemberView {
	rev, _ := strconv.ParseInt(r.GetString("rev"), 10, 64)
	return directoryMemberView{r.GetString("account"), rev, r.GetString("role"), r.GetString("state")}
}
func directoryRegister(g *router.RouterGroup[*core.RequestEvent], events *omniEvents) {
	sync := func(e *core.RequestEvent) error { return directorySync(e, events, nil, nil) }
	g.POST("/directory/verify", directoryVerifyRegistration)
	g.POST("/directory/deregister", sync)
	g.GET("/directory/members", sync)
	g.PUT("/directory/members/{account}", sync)
	g.POST("/directory/members/{account}/sessions/revoke", sync)
	directoryRegisterLinkReview(g)
	verifier := newDirectoryVerifier()
	g.POST("/devices/exchange", verifier.exchange)
	g.GET("/me/device-prefs", directoryPrefs)
	g.PUT("/me/device-prefs", directoryPrefs)
	g.GET("/auth/oidc/start", verifier.oidcStart)
	g.GET("/auth/oidc/callback", verifier.oidcCallback).Unbind(apis.DefaultActivityLoggerMiddlewareId)
}

// directoryVerifyRegistration proves that the operator configured the secret
// issued for this origin and tenant, without returning the secret itself.
func directoryVerifyRegistration(e *core.RequestEvent) error {
	secret := os.Getenv("MEGAMIND_REGISTRATION_SECRET")
	if file := os.Getenv("MEGAMIND_REGISTRATION_SECRET_FILE"); file != "" {
		info, err := os.Stat(file)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 4096 {
			return directoryError(503, "upstream_unavailable", "Registration configuration unavailable.").write(e)
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			return directoryError(503, "upstream_unavailable", "Registration configuration unavailable.").write(e)
		}
		secret = strings.TrimRight(string(raw), "\r\n")
	}
	if secret == "" {
		return omniError(e, "not_found")
	}
	var in struct{ Nonce string }
	dec := json.NewDecoder(io.LimitReader(e.Request.Body, 4097))
	if dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF || in.Nonce == "" || len(in.Nonce) > 256 {
		return directoryError(400, "invalid_request", "Invalid registration nonce.").write(e)
	}
	tenant := Tenant()
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprint(mac, in.Nonce+"\n"+tenant)
	return e.JSON(200, map[string]string{"tenant": tenant, "hmac": fmt.Sprintf("%x", mac.Sum(nil))})
}

// Extensions share the signed directory transaction and replay cache. The
// post-commit callback is not run for a replay.
func directorySync(e *core.RequestEvent, events *omniEvents, apply func(core.App, []byte) (directoryReply, error), committed func()) error {
	failure := directorySignedError
	if apply != nil {
		failure = directoryError
	}
	deregister := e.Request.Method == http.MethodPost && e.Request.URL.Path == directoryDeregisterPath()
	if apply == nil && !deregister && !directoryAccountLogin() && !directoryEnforced(e.App) {
		return directoryFeatureDisabled(e, "account_login", "MEGAMIND_ACCOUNT_LOGIN")
	}
	header, ok := strings.CutPrefix(e.Request.Header.Get("Authorization"), "MegamindDirectory ts=")
	ts, sig, found := strings.Cut(header, ",sig=")
	stamp, err := strconv.ParseInt(ts, 10, 64)
	bad := failure(401, "bad_signature", "Invalid directory signature.")
	if !ok || !found || err != nil || len(sig) != base64.StdEncoding.EncodedLen(ed25519.SignatureSize) {
		return bad.write(e)
	}
	now := time.Now().Unix()
	if stamp < now-300 || stamp > now+300 {
		return failure(401, "stale_signature", "Directory signature is too old or too far in the future.").write(e)
	}
	signature, sigErr := base64.StdEncoding.Strict().DecodeString(sig)
	key, keyErr := base64.StdEncoding.DecodeString(strings.TrimSpace(os.Getenv("MEGAMIND_DIRECTORY_KEY")))
	if sigErr != nil || len(signature) != ed25519.SignatureSize || keyErr != nil || len(key) != ed25519.PublicKeySize {
		return bad.write(e)
	}
	raw, err := io.ReadAll(http.MaxBytesReader(e.Response, e.Request.Body, 8<<10))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return failure(413, "payload_too_large", "Directory request exceeds its body limit.").write(e)
		}
		return failure(400, "invalid_request", "Invalid request body.").write(e)
	}
	hash := omniHash(string(raw))
	input := strings.Join([]string{"megamind-directory-v1", Tenant(), e.Request.Method, e.Request.URL.EscapedPath(), ts, hash}, "\n")
	if !ed25519.Verify(key, []byte(input), signature) {
		return bad.write(e)
	}
	replay := ts + "," + base64.StdEncoding.EncodeToString(signature)
	var result directoryReply
	var removedUser string
	var applied bool
	err = e.App.RunInTransaction(func(tx core.App) error {
		p := dbx.Params{"key": replay, "now": now}
		if _, err := tx.DB().NewQuery(`DELETE FROM mm_directory_replays WHERE expires <= {:now}`).Bind(p).Execute(); err != nil {
			return err
		}
		err := tx.DB().NewQuery(`SELECT status,body FROM mm_directory_replays WHERE signature={:key}`).Bind(p).One(&result)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		err = nil
		if deregister {
			if len(raw) != 0 {
				result = failure(400, "invalid_request", "Expected an empty request body.")
				return nil
			}
			if err := directoryDisable(tx); err != nil {
				return err
			}
			result = directoryJSON(200, map[string]bool{"deregistered": true})
			return nil
		}
		if disabled, err := directoryDisabled(tx); err != nil {
			return err
		} else if disabled {
			result = failure(410, "hub_deregistered", "This hub is no longer in service.")
			return nil
		}
		switch {
		case apply != nil:
			result, err = apply(tx, raw)
			applied = true

		case e.Request.Method == http.MethodGet:
			rows, err := tx.FindRecordsByFilter("mm_members", "", "account", 0, 0)
			if err != nil {
				return err
			}
			// Positive evidence only: no labels, timestamps, credentials or device IDs
			// leave the hub. Older controllers ignore this optional field.
			var owners []string
			if err := tx.DB().NewQuery(`SELECT DISTINCT owner FROM mm_devices
              WHERE source='exchange' AND revoked_at='' AND julianday(expires_at)>julianday('now')`).Column(&owners); err != nil {
				return err
			}
			registered := make(map[string]bool, len(owners))
			for _, id := range owners {
				registered[id] = true
			}
			type summary struct {
				directoryMemberView
				Registered bool `json:"has_exchange_device,omitempty"`
			}
			views := make([]summary, 0, len(rows))
			for _, r := range rows {
				v := directoryView(r)
				views = append(views, summary{v, v.State == "active" && registered[r.GetString("user")]})
			}
			result = directoryJSON(200, views)
		case e.Request.Method == http.MethodPut:
			result, removedUser, err = directoryApply(tx, e.Request.PathValue("account"), raw, hash)
		case e.Request.Method == http.MethodPost:
			account := e.Request.PathValue("account")
			// Older controllers send an empty body; their assertions lack epochs
			// and are not accepted by this hub.
			if len(raw) != 0 {
				var in struct {
					Generation int64 `json:"generation"`
				}
				if !directoryAccount.MatchString(account) || json.Unmarshal(raw, &in) != nil || in.Generation < 1 {
					result = failure(400, "invalid_request", "Invalid session generation.")
					break
				}
				params := dbx.Params{"account": account, "generation": in.Generation}
				updated, err := tx.DB().NewQuery(`INSERT INTO mm_directory_epochs(account,session_floor) VALUES ({:account},{:generation})
			 ON CONFLICT(account) DO UPDATE SET session_floor=excluded.session_floor WHERE excluded.session_floor>session_floor`).Bind(params).Execute()
				if err != nil {
					return err
				}
				n, err := updated.RowsAffected()
				if err != nil {
					return err
				}
				if n == 0 {
					result = directoryReply{200, directoryOK}
					break
				}
			}
			member, findErr := directoryFind(tx, "account", e.Request.PathValue("account"))
			if findErr == nil {
				removedUser = member.GetString("user")
				err = directoryRevokeSessions(tx, removedUser, time.Now())
			} else if !errors.Is(findErr, sql.ErrNoRows) {
				err = findErr
			} else {
				err = nil
			}
			result = directoryReply{200, directoryOK}
		}
		if err != nil {
			return err
		}
		_, err = tx.DB().NewQuery(`INSERT INTO mm_directory_replays VALUES ({:key},{:expires},{:status},{:body})`).Bind(dbx.Params{"key": replay, "expires": now + 600, "status": result.Status, "body": result.Body}).Execute()
		return err
	})
	if err != nil {
		if apply == nil {
			e.App.Logger().Error("directory sync failed", "error", err)
		} else if strings.Contains(e.Request.URL.Path, "/directory/github") {
			e.App.Logger().Error("directory GitHub push failed")
		} else {
			e.App.Logger().Error("directory link review failed")
		}
		return failure(503, "upstream_unavailable", "Directory unavailable.").write(e)
	}
	if applied && result.Status == http.StatusAccepted && committed != nil {
		committed()
	}
	if deregister && result.Status == 200 {
		events.disable()
		for _, client := range e.App.SubscriptionsBroker().Clients() {
			client.Discard()
		}
	}
	if removedUser != "" {
		events.closeOwner(removedUser)
		directoryCloseRealtime(e.App, removedUser)
	}
	return result.write(e)
}

func directoryApply(tx core.App, account string, raw []byte, hash string) (directoryReply, string, error) {
	var in directoryMemberInput
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	invalid := directorySignedError(400, "invalid_request", "Invalid directory member.")
	if !directoryAccount.MatchString(account) || dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF || in.Rev < 1 || (in.Role != "owner" && in.Role != "creator") || (in.State != "active" && in.State != "removed") {
		return invalid, "", nil
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email || address.Name != "" {
		return invalid, "", nil
	}
	member, err := directoryFind(tx, "account", account)
	var user *core.Record
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.FindFirstRecordByFilter("users", "email:lower = {:email}", dbx.Params{"email": email})
		if err == nil {
			return directorySignedError(409, "link_required", "This existing user needs a reviewed account link."), "", nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return directoryReply{}, "", err
		}
		users, err := tx.FindCollectionByNameOrId("users")
		if err != nil {
			return directoryReply{}, "", err
		}
		user = core.NewRecord(users)
		user.SetEmail(email)
		user.SetPassword(security.RandomString(48))
		user.SetVerified(true)
		members, err := tx.FindCollectionByNameOrId("mm_members")
		if err != nil {
			return directoryReply{}, "", err
		}
		member = core.NewRecord(members)
		member.Set("account", account)
	} else if err != nil {
		return directoryReply{}, "", err
	} else {
		rev := directoryView(member).Rev
		if in.Rev < rev {
			return directoryJSON(200, map[string]any{"stale": true, "rev": rev}), "", nil
		}
		if in.Rev == rev {
			if member.GetString("body_hash") != hash {
				return directorySignedError(409, "rev_conflict", "This revision has a different body."), "", nil
			}
			return directoryReply{200, directoryOK}, "", nil
		}
		user, err = tx.FindRecordById("users", member.GetString("user"))
		if err != nil {
			return directoryReply{}, "", err
		}
	}
	// The linked local email is retained; site email is not a local login identity update.
	user.Set("name", in.Name)
	user.Set("role", "user")
	if err := tx.Save(user); err != nil {
		return directoryReply{}, "", err
	}
	member.Set("user", user.Id)
	member.Set("rev", strconv.FormatInt(in.Rev, 10))
	member.Set("body_hash", hash)
	member.Set("state", in.State)
	member.Set("role", in.Role)
	if err := tx.Save(member); err != nil {
		return directoryReply{}, "", err
	}
	if in.State == "removed" {
		if _, err := tx.DB().NewQuery(`INSERT INTO mm_directory_epochs(account,membership_floor) VALUES ({:account},{:rev})
		 ON CONFLICT(account) DO UPDATE SET membership_floor=excluded.membership_floor`).Bind(dbx.Params{"account": account, "rev": in.Rev}).Execute(); err != nil {
			return directoryReply{}, "", err
		}
		if err := directoryRemove(tx, user.Id, account, in.Rev); err != nil {
			return directoryReply{}, "", err
		}
		return directoryReply{200, directoryOK}, user.Id, nil
	}
	if err := directoryEnsureHandle(tx, user); err != nil {
		return directoryReply{}, "", err
	}
	return directoryReply{200, directoryOK}, "", nil
}

func directoryDisable(tx core.App) error {
	r, err := tx.DB().NewQuery(`INSERT INTO mm_directory_disabled VALUES (1) ON CONFLICT DO NOTHING`).Execute()
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	for _, sql := range []string{
		`UPDATE mm_devices SET revoked_at={:now} WHERE revoked_at=''`,
		`UPDATE mm_directory_settings SET github_token='',github_expires_at='' WHERE id=1`,
		`DELETE FROM mm_oauth_codes`,
		`DELETE FROM mm_device_enrollments`,
	} {
		if _, err := tx.DB().NewQuery(sql).Bind(dbx.Params{"now": omniDate(time.Now())}).Execute(); err != nil {
			return err
		}
	}
	users, err := tx.FindRecordsByFilter("users", "", "", 0, 0)
	if err != nil {
		return err
	}
	for _, user := range users {
		user.RefreshTokenKey()
		if err := tx.Save(user); err != nil {
			return err
		}
	}
	return nil
}

func directoryRevokeSessions(tx core.App, user string, now time.Time) error {
	p := dbx.Params{"user": user, "now": omniDate(now)}
	if _, err := tx.DB().NewQuery(`UPDATE mm_devices SET revoked_at={:now} WHERE owner={:user} AND revoked_at=''`).Bind(p).Execute(); err != nil {
		return err
	}
	row, err := tx.FindRecordById("users", user)
	if err != nil {
		return err
	}
	row.RefreshTokenKey()
	return tx.Save(row)
}
func directoryRemove(tx core.App, user, account string, rev int64) error {
	now := time.Now()
	if err := directoryRevokeSessions(tx, user, now); err != nil {
		return err
	}
	p := dbx.Params{"user": user, "now": omniDate(now), "slug": Tenant(), "account": account, "rev": rev}
	for _, q := range []string{
		`DELETE FROM mm_oauth_codes WHERE owner={:user}`,
		`DELETE FROM mm_device_enrollments WHERE approving_user={:user} AND device=''`,
		`UPDATE mm_device_commands SET status='cancelled',acked_at={:now} WHERE status IN ('queued','running') AND (actor={:user} OR device IN (SELECT id FROM mm_devices WHERE owner={:user}))`,
		`UPDATE mm_operator_grants SET revoked_at={:now} WHERE actor={:user} AND revoked_at=''`,
		`UPDATE mm_requests SET board_state='open',claim_session='',revision=revision+1,acked_at='',handled_at='',inbox_handled_by_session='',updated_at={:now} WHERE board_state='claimed' AND claim_session IN (SELECT session_id FROM mm_agents WHERE owner={:user})`,
		`UPDATE mm_agents SET closed=1,work=NULL WHERE owner={:user}`,
		`INSERT INTO mm_directory_outbox(kind,slug,user,account,rev,created_at) VALUES ('member_removed',{:slug},{:user},{:account},{:rev},{:now})`,
	} {
		if _, err := tx.DB().NewQuery(q).Bind(p).Execute(); err != nil {
			return err
		}
	}
	return nil
}

func directoryLink(tx core.App, account, id string) error {
	if !directoryAccount.MatchString(account) {
		return errors.New("invalid account ID")
	}
	user, err := tx.FindRecordById("users", id)
	if err != nil {
		return err
	}
	role := "creator"
	switch user.GetString("role") {
	case "admin":
		role = "owner"
	case "user":
	default:
		return fmt.Errorf("user %s has unsupported legacy role %q", id, user.GetString("role"))
	}
	existing, err := directoryFind(tx, "account", account)
	if err == nil && existing.GetString("user") == id {
		return nil
	}
	if err == nil {
		return errors.New("account already linked to a different user")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	members, err := tx.FindCollectionByNameOrId("mm_members")
	if err != nil {
		return err
	}
	member := core.NewRecord(members)
	member.Set("account", account)
	member.Set("user", id)
	member.Set("rev", "0")
	member.Set("role", role)
	member.Set("state", "active")
	// Keep the legacy role before account login/cutover. The first site PUT normalizes it.
	return tx.Save(member)
}

// ImportDirectoryLinks imports the reviewed file from the hub data directory.
func ImportDirectoryLinks(app core.App, file string) error {
	raw, err := os.ReadFile(filepath.Join(app.DataDir(), file))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var links []struct {
		Account string `json:"account"`
		User    string `json:"user"`
	}
	if err := json.Unmarshal(raw, &links); err != nil {
		return err
	}
	for _, link := range links {
		if err := directoryLink(app, link.Account, link.User); err != nil {
			return fmt.Errorf("directory link %s: %w", link.Account, err)
		}
	}
	return nil
}
