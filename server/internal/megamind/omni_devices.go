package megamind

import (
	"container/list"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// OMNI_ALLOW_LOCAL_HTTP is only for explicit loopback testing. TLS-terminating
// proxies must be enumerated in OMNI_TRUSTED_PROXY_CIDRS (comma-separated).
// Unlike unrestricted forwarded headers, these are checked against the peer IP.
func omniPeer(e *core.RequestEvent) (string, bool) {
	host, _, err := net.SplitHostPort(e.Request.RemoteAddr)
	if err != nil {
		host = e.Request.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip != nil {
		for _, s := range strings.Split(env("TRUSTED_PROXY_CIDRS"), ",") {
			_, network, err := net.ParseCIDR(strings.TrimSpace(s))
			if err == nil && network.Contains(ip) {
				return host, true
			}
		}
	}
	return host, false
}
func omniIP(e *core.RequestEvent) string {
	host, trusted := omniPeer(e)
	if trusted { // Nearest forwarded address only; proxies must overwrite/append this header.
		parts := strings.Split(e.Request.Header.Get("X-Forwarded-For"), ",")
		if ip := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); ip != nil {
			return ip.String()
		}
	}
	return host
}
func omniSecure(e *core.RequestEvent) bool {
	if e.Request.TLS != nil {
		return true
	}
	peer, trusted := omniPeer(e)
	if trusted && e.Request.Header.Get("X-Forwarded-Proto") == "https" {
		return true
	}
	ip := net.ParseIP(peer)
	return env("ALLOW_LOCAL_HTTP") == "true" && ip != nil && ip.IsLoopback()
}
func omniVerificationURI() (string, error) {
	u, err := url.Parse(os.Getenv("APP_URL"))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("invalid APP_URL origin")
	}
	local := u.Hostname() == "localhost"
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		local = ip.IsLoopback()
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && local && env("ALLOW_LOCAL_HTTP") == "true") {
		return "", errors.New("invalid APP_URL scheme")
	}
	u.Path = "/devices/approve"
	u.RawPath = ""
	return u.String(), nil
}

const omniRateCapacity = 20000

type omniRateWindow struct {
	key   string
	start time.Time
	count int
}

type omniRateBucket struct {
	mu      sync.Mutex
	windows map[string]*list.Element
	order   list.List // Oldest window first. Increments never change its start.
}

func (b *omniRateBucket) remove(entry *list.Element) {
	delete(b.windows, entry.Value.(*omniRateWindow).key)
	b.order.Remove(entry)
}

func (b *omniRateBucket) allow(now time.Time, keys []string, limits []int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.windows == nil {
		b.windows = make(map[string]*list.Element)
	}
	// Concurrent calls can acquire the mutex out of timestamp order.
	if last := b.order.Back(); last != nil && now.Before(last.Value.(*omniRateWindow).start) {
		now = last.Value.(*omniRateWindow).start
	}
	// Each window is added and removed once. No scan of active windows.
	for oldest := b.order.Front(); oldest != nil && now.Sub(oldest.Value.(*omniRateWindow).start) >= time.Minute; oldest = b.order.Front() {
		b.remove(oldest)
	}
	missing := 0
	for i, key := range keys {
		if entry := b.windows[key]; entry == nil {
			missing++
		} else if entry.Value.(*omniRateWindow).count >= limits[i] {
			return false
		}
	}
	for entry := b.order.Front(); len(b.windows)+missing > omniRateCapacity; {
		next := entry.Next()
		if !slices.Contains(keys, entry.Value.(*omniRateWindow).key) {
			b.remove(entry)
		}
		entry = next
	}
	for _, key := range keys {
		entry := b.windows[key]
		if entry == nil {
			entry = b.order.PushBack(&omniRateWindow{key: key, start: now})
			b.windows[key] = entry
		}
		entry.Value.(*omniRateWindow).count++
	}
	return true
}

type omniDevices struct {
	public        omniRateBucket
	authenticated omniRateBucket
}

func newOmniDevices() *omniDevices { return &omniDevices{} }

func (b *omniRateBucket) rate(e *core.RequestEvent, keys []string, limits []int) bool {
	if b.allow(time.Now(), keys, limits) {
		return true
	}
	e.Response.Header().Set("Retry-After", "60")
	return false
}

func (d *omniDevices) rate(e *core.RequestEvent, keys []string, limits []int) bool {
	return d.authenticated.rate(e, keys, limits)
}

func omniHash(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }
func omniCandidate(e *core.RequestEvent) string {
	if token := omniDeviceBearer(e); token != "" {
		return omniHash(token)
	}
	return ""
}

// omniDeviceBearer returns the well-formed 32-byte device bearer, or "".
func omniDeviceBearer(e *core.RequestEvent) string {
	h := e.Request.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	token := strings.TrimPrefix(h, "Bearer ")
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(decoded) != 32 || base64.RawURLEncoding.EncodeToString(decoded) != token {
		return ""
	}
	return token
}
func omniCodeHash(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if len(s) != 12 {
		return ""
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789ABCDEFGHJKMNPQRSTVWXYZ", c) {
			return ""
		}
	}
	return omniHash(s)
}
func omniStamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }
func omniDate(t time.Time) string  { return t.UTC().Format("2006-01-02 15:04:05.000Z") }
func omniExpired(r *core.Record, field string) bool {
	return !r.GetDateTime(field).Time().After(time.Now())
}
func omniEnrollmentStatus(r *core.Record) string {
	if r.GetString("status") == "pending" && omniExpired(r, "expires_at") {
		return "expired"
	}
	return r.GetString("status")
}
func omniDeviceStatus(r *core.Record) string {
	if !r.GetDateTime("revoked_at").IsZero() {
		return "revoked"
	}
	if omniExpired(r, "expires_at") {
		return "expired"
	}
	return "active"
}
func omniDBError(e *core.RequestEvent, err error) error {
	var f *omniFailure
	if errors.As(err, &f) {
		return omniWriteError(e, f)
	}
	return omniError(e, "upstream_unavailable")
}

// Opportunistic and scheduled deletion keep enrollment metadata bounded without
// touching devices, users, or monitoring credentials.
func omniCleanup(app core.App) error {
	_, err := app.DB().NewQuery("DELETE FROM mm_device_enrollments WHERE retain_until <= {:now}").Bind(dbx.Params{"now": omniDate(time.Now())}).Execute()
	return err
}
func (d *omniDevices) start(e *core.RequestEvent) error {
	// Enrollment starts anonymously; an existing bearer is not an enrollment proof.
	if e.Request.Header.Get("Authorization") != "" {
		return omniError(e, "unauthenticated")
	}
	if !d.public.rate(e, []string{"start:" + omniIP(e)}, []int{5}) {
		return omniError(e, "rate_limited")
	}
	uri, err := omniVerificationURI()
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	var input struct {
		Label          string `json:"label"`
		CredentialHash string `json:"credential_hash"`
	}
	if omniDecode(e, &input) != nil || !omniLabel(input.Label) || len(input.CredentialHash) != 64 {
		return omniError(e, "invalid_request")
	}
	hash, err := hex.DecodeString(input.CredentialHash)
	if err != nil || len(hash) != 32 || hex.EncodeToString(hash) != input.CredentialHash {
		return omniError(e, "invalid_request")
	}
	random := make([]byte, 12)
	if _, err := rand.Read(random); err != nil {
		return omniError(e, "upstream_unavailable")
	}
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	for i := range random {
		random[i] = alphabet[int(random[i])&31]
	}
	code := string(random)
	now := time.Now()
	var enrollment *core.Record
	err = e.App.RunInTransaction(func(tx core.App) error {
		if err := omniCleanup(tx); err != nil {
			return err
		}
		for _, col := range []string{"mm_devices", "mm_device_enrollments"} {
			count, err := tx.CountRecords(col, dbx.HashExp{"credential_hash": input.CredentialHash})
			if err != nil {
				return err
			}
			if count > 0 {
				return omniFail("conflict")
			}
		}
		col, err := tx.FindCollectionByNameOrId("mm_device_enrollments")
		if err != nil {
			return err
		}
		enrollment = core.NewRecord(col)
		enrollment.Set("credential_hash", input.CredentialHash)
		enrollment.Set("code_hash", omniHash(code))
		enrollment.Set("label", input.Label)
		enrollment.Set("status", "pending")
		enrollment.Set("expires_at", now.Add(10*time.Minute))
		enrollment.Set("retain_until", now.Add(10*time.Minute+24*time.Hour))
		return tx.Save(enrollment)
	})
	if err != nil {
		return omniDBError(e, err)
	}
	return e.JSON(http.StatusOK, map[string]any{"enrollment_id": enrollment.Id, "user_code": code, "verification_uri": uri, "expires_at": omniStamp(enrollment.GetDateTime("expires_at").Time()), "poll_interval_seconds": 5})
}
func (d *omniDevices) poll(e *core.RequestEvent) error {
	id := e.Request.PathValue("id")
	if !omniID.MatchString(id) {
		return omniError(e, "unauthenticated")
	}
	if !d.public.rate(e, []string{"poll-ip:" + omniIP(e), "poll:" + id}, []int{60, 12}) {
		return omniError(e, "rate_limited")
	}
	hash := omniCandidate(e)
	if hash == "" {
		return omniError(e, "unauthenticated")
	}
	r, err := e.App.FindRecordById("mm_device_enrollments", id)
	if err != nil || omniExpired(r, "retain_until") || subtle.ConstantTimeCompare([]byte(hash), []byte(r.GetString("credential_hash"))) != 1 {
		return omniError(e, "unauthenticated")
	}
	response := map[string]any{"status": omniEnrollmentStatus(r)}
	if response["status"] == "approved" {
		device, err := e.App.FindRecordById("mm_devices", r.GetString("device"))
		if err != nil {
			return omniError(e, "upstream_unavailable")
		}
		if !omniDeviceAllows(device, "") || omniDeviceStatus(device) != "active" {
			return omniError(e, "unauthenticated")
		}
		if f := directoryCheckUser(e.App, device.GetString("owner")); f != nil {
			return omniWriteError(e, f)
		}
		response["device_id"] = device.Id
		response["device_expires_at"] = omniStamp(device.GetDateTime("expires_at").Time())
	}
	return e.JSON(http.StatusOK, response)
}
func (d *omniDevices) enrollmentAction(action string) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		user, f := omniBrowserUser(e)
		if f != nil {
			return omniWriteError(e, f)
		}
		if !d.rate(e, []string{"approval-user:" + user.Id, "approval-ip:" + omniIP(e)}, []int{5, 5}) {
			return omniError(e, "rate_limited")
		}
		var input struct {
			UserCode string `json:"user_code"`
			Confirm  *bool  `json:"confirm,omitempty"`
		}
		if omniDecode(e, &input) != nil || omniCodeHash(input.UserCode) == "" || (action == "approve" && (input.Confirm == nil || !*input.Confirm)) || (action != "approve" && input.Confirm != nil) {
			return omniError(e, "invalid_request")
		}
		var response map[string]any
		err := e.App.RunInTransaction(func(tx core.App) error {
			// Approval/revocation ownership comes only from a freshly validated PB user.
			if f := directoryCheckBrowserWrite(e, tx, user); f != nil {
				return f
			}
			if _, f := omniCurrentUser(tx, user.Id); f != nil {
				return f
			}
			r, err := tx.FindFirstRecordByFilter("mm_device_enrollments", "code_hash = {:hash}", dbx.Params{"hash": omniCodeHash(input.UserCode)})
			if err != nil || omniExpired(r, "retain_until") {
				return omniFail("not_found")
			}
			status := omniEnrollmentStatus(r)
			if action == "inspect" {
				response = map[string]any{"label": r.GetString("label"), "expires_at": omniStamp(r.GetDateTime("expires_at").Time()), "status": status}
				return nil
			}
			if status != "pending" {
				return omniFail("conflict")
			}
			now := time.Now()
			if action == "deny" {
				r.Set("status", "denied")
				response = map[string]any{"status": "denied"}
			} else {
				col, err := tx.FindCollectionByNameOrId("mm_devices")
				if err != nil {
					return err
				}
				device := core.NewRecord(col)
				device.Set("owner", user.Id)
				device.Set("label", r.GetString("label"))
				device.Set("credential_hash", r.GetString("credential_hash"))
				device.Set("created_at", now)
				device.Set("expires_at", now.Add(365*24*time.Hour))
				if err := tx.Save(device); err != nil {
					return err
				}
				r.Set("status", "approved")
				r.Set("approving_user", user.Id)
				r.Set("device", device.Id)
				response = map[string]any{"device_id": device.Id, "status": "approved"}
			}
			r.Set("retain_until", now.Add(24*time.Hour))
			return tx.Save(r)
		})
		if err != nil {
			return omniDBError(e, err)
		}
		return e.JSON(http.StatusOK, response)
	}
}
func (d *omniDevices) list(e *core.RequestEvent) error {
	user, f := omniBrowserUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	filter := "owner = {:owner}"
	if directoryAdmin(e.App, user) {
		filter = ""
	}
	records, err := e.App.FindRecordsByFilter("mm_devices", filter, "-created_at", 0, 0, dbx.Params{"owner": user.Id})
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	items := make([]map[string]any, 0, len(records))
	for _, r := range records {
		var revoked, used any
		if !r.GetDateTime("revoked_at").IsZero() {
			revoked = omniStamp(r.GetDateTime("revoked_at").Time())
		}
		if !r.GetDateTime("last_used_at").IsZero() {
			used = omniStamp(r.GetDateTime("last_used_at").Time())
		}
		items = append(items, map[string]any{"id": r.Id, "label": r.GetString("label"), "owner_id": r.GetString("owner"), "status": omniDeviceStatus(r), "created_at": omniStamp(r.GetDateTime("created_at").Time()), "expires_at": omniStamp(r.GetDateTime("expires_at").Time()), "revoked_at": revoked, "last_used_at": used})
	}
	return e.JSON(http.StatusOK, map[string]any{"items": items})
}
func (d *omniDevices) revoke(e *core.RequestEvent) error {
	user, f := omniBrowserUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	err := e.App.RunInTransaction(func(tx core.App) error {
		if f := directoryCheckBrowserWrite(e, tx, user); f != nil {
			return f
		}
		user, f := omniCurrentUser(tx, user.Id)
		if f != nil {
			return f
		}
		r, err := tx.FindRecordById("mm_devices", e.Request.PathValue("id"))
		if err != nil {
			return omniFail("not_found")
		}
		if r.GetString("owner") != user.Id && !directoryAdmin(tx, user) {
			return omniFail("forbidden")
		}
		if !r.GetDateTime("revoked_at").IsZero() {
			return nil
		}
		r.Set("revoked_at", time.Now())
		return tx.Save(r)
	})
	if err != nil {
		return omniDBError(e, err)
	}
	return e.JSON(http.StatusOK, map[string]any{"status": "revoked"})
}

// omniSelfRevokesPerIPPerMin bounds self-revoke calls per client IP, counted
// before the bearer is looked up so unknown bearers are throttled too.
const omniSelfRevokesPerIPPerMin = 30

// selfRevoke is contract §6 POST <api>/devices/self/revoke: the device bearer
// revokes its own device and nothing else. It is idempotent: a bearer whose
// device is already revoked or expired still matches the stored hash and gets
// 200 again. Only an unknown bearer gets 401. The owner's account state is not
// checked, because revoking only removes access.
func (d *omniDevices) selfRevoke(e *core.RequestEvent) error {
	if !d.public.rate(e, []string{"self-revoke-ip:" + omniIP(e)}, []int{omniSelfRevokesPerIPPerMin}) {
		return omniError(e, "rate_limited")
	}
	hash := omniCandidate(e)
	if hash == "" {
		return omniError(e, "unauthenticated")
	}
	err := e.App.RunInTransaction(func(tx core.App) error {
		device, err := tx.FindFirstRecordByFilter("mm_devices", "credential_hash = {:hash}", dbx.Params{"hash": hash})
		if err != nil || !omniDeviceAllows(device, "") {
			return omniFail("unauthenticated")
		}
		if !device.GetDateTime("revoked_at").IsZero() {
			return nil
		}
		device.Set("revoked_at", time.Now())
		return tx.Save(device)
	})
	if err != nil {
		return omniDBError(e, err)
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(http.StatusOK, map[string]bool{"revoked": true})
}

// omniRotationGrace is how long the replaced bearer may repeat its rotation.
// It only reaches the rotate route; every other route rejects it at once. The
// window also ends early on the first authenticated use of the new bearer.
const omniRotationGrace = 2 * time.Minute

// omniRotationsPerMin bounds rotations per device, replays included.
const omniRotationsPerMin = 5

// omniRotationsPerIPPerMin bounds rotate calls per client IP, counted before
// the bearer is looked up so unknown bearers are throttled too.
const omniRotationsPerIPPerMin = 30

const omniRotationFilter = "credential_hash = {:hash} || (previous_credential_hash = {:hash} && previous_valid_until > {:now})"

// omniRotatedCredential derives the issued credential from the old bearer and
// a server-side nonce. A replay with the old bearer yields the same credential;
// neither the stored nonce nor the old bearer alone is enough to compute it.
func omniRotatedCredential(nonce, old string) string {
	mac := hmac.New(sha256.New, []byte(nonce))
	mac.Write([]byte(old))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// rotate replaces the active bearer hash without changing the device or its TTL.
// The replaced bearer may repeat the call for omniRotationGrace and receives
// the same credential, so a lost response does not strand the device. No
// third credential is issued from the old bearer.
func (d *omniDevices) rotate(e *core.RequestEvent) error {
	// Public bucket: counted before authentication, like ssh-key-ip.
	if !d.public.rate(e, []string{"rotate-ip:" + omniIP(e)}, []int{omniRotationsPerIPPerMin}) {
		return omniError(e, "rate_limited")
	}
	token := omniDeviceBearer(e)
	if token == "" {
		return omniError(e, "unauthenticated")
	}
	hash := omniHash(token)
	params := func() dbx.Params { return dbx.Params{"hash": hash, "now": omniDate(time.Now())} }
	found, err := e.App.FindFirstRecordByFilter("mm_devices", omniRotationFilter, params())
	if err != nil || !omniDeviceAllows(found, "") || omniDeviceStatus(found) != "active" {
		return omniError(e, "unauthenticated")
	}
	if !d.rate(e, []string{"rotate:" + found.Id}, []int{omniRotationsPerMin}) {
		return omniError(e, "rate_limited")
	}
	var credential, id, expires string
	err = e.App.RunInTransaction(func(tx core.App) error {
		device, err := tx.FindFirstRecordByFilter("mm_devices", omniRotationFilter, params())
		if err != nil || !omniDeviceAllows(device, "") || omniDeviceStatus(device) != "active" {
			return omniFail("unauthenticated")
		}
		if _, f := omniCurrentUser(tx, device.GetString("owner")); f != nil {
			return f
		}
		id, expires = device.Id, omniStamp(device.GetDateTime("expires_at").Time())
		if device.GetString("credential_hash") != hash {
			// Replay inside the grace window: re-derive, never issue anew.
			credential = omniRotatedCredential(device.GetString("rotation_nonce"), token)
			if device.GetString("rotation_nonce") == "" || subtle.ConstantTimeCompare([]byte(omniHash(credential)), []byte(device.GetString("credential_hash"))) != 1 {
				return omniFail("unauthenticated")
			}
			return nil
		}
		var secret [32]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return err
		}
		nonce := base64.RawURLEncoding.EncodeToString(secret[:])
		credential = omniRotatedCredential(nonce, token)
		device.Set("credential_hash", omniHash(credential))
		device.Set("previous_credential_hash", hash)
		device.Set("previous_valid_until", time.Now().Add(omniRotationGrace))
		device.Set("rotation_nonce", nonce)
		return tx.Save(device)
	})
	if err != nil {
		return omniDBError(e, err)
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(http.StatusOK, map[string]string{"credential": credential, "device_id": id, "expires_at": expires})
}

// Presence bookkeeping only: never called for revoked/expired credentials,
// throttled to one write per device per minute, and unable to fail a request.
// Nothing about the credential is written or logged.
func omniTouchDevice(app core.App, device *core.Record) {
	now := time.Now()
	if last := device.GetDateTime("last_used_at").Time(); !last.IsZero() && now.Sub(last) < time.Minute {
		return
	}
	// Single-column conditional update: the in-memory record may be stale, so a
	// concurrent revoke must never be overwritten and the throttle is re-checked
	// in SQL. Errors are ignored: presence must not fail or log a request.
	_, _ = app.DB().NewQuery(`UPDATE mm_devices SET last_used_at = {:now}
		WHERE id = {:id}
		  AND (revoked_at = '' OR revoked_at IS NULL)
		  AND (last_used_at = '' OR last_used_at IS NULL OR last_used_at < {:threshold})`).
		Bind(dbx.Params{"now": omniDate(now), "id": device.Id, "threshold": omniDate(now.Add(-time.Minute))}).Execute()
}

// Empty audience means ordinary devices only. A non-empty audience is passed
// explicitly by the MCP POST handler; unknown device sources fail closed.
func omniDeviceAllows(device *core.Record, audience string) bool {
	switch device.GetString("source") {
	case "", "exchange":
		return true
	case "oauth":
		return audience != "" && device.GetString("oauth_audience") == audience
	default:
		return false
	}
}

func omniDeviceUser(e *core.RequestEvent) (*core.Record, *core.Record, *omniFailure) {
	return omniDeviceUserForAudience(e, "")
}

func omniDeviceUserForAudience(e *core.RequestEvent, audience string) (*core.Record, *core.Record, *omniFailure) {
	hash := omniCandidate(e)
	if hash == "" {
		return nil, nil, omniFail("unauthenticated")
	}
	device, err := e.App.FindFirstRecordByFilter("mm_devices", "credential_hash = {:hash}", dbx.Params{"hash": hash})
	if err != nil || !omniDeviceAllows(device, audience) || omniDeviceStatus(device) != "active" {
		return nil, nil, omniFail("unauthenticated")
	}
	user, f := omniCurrentUser(e.App, device.GetString("owner"))
	if f == nil {
		omniRetirePreviousCredential(e.App, device)
	}
	return user, device, f
}

// omniRetirePreviousCredential ends the rotation grace window once the new
// bearer authenticates: the client holds it, so the replaced bearer may no
// longer replay the rotation. The update is conditional on the current hash,
// so it never clears the window of a newer rotation. Errors are ignored: the
// window still closes on its own at previous_valid_until.
func omniRetirePreviousCredential(app core.App, device *core.Record) {
	if device.GetString("previous_credential_hash") == "" {
		return
	}
	_, _ = app.DB().NewQuery(`UPDATE mm_devices
		SET previous_credential_hash = '', previous_valid_until = '', rotation_nonce = ''
		WHERE id = {:id} AND credential_hash = {:hash} AND previous_credential_hash != ''`).
		Bind(dbx.Params{"id": device.Id, "hash": device.GetString("credential_hash")}).Execute()
	device.Set("previous_credential_hash", "")
	device.Set("previous_valid_until", "")
	device.Set("rotation_nonce", "")
}
