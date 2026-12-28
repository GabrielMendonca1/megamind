package megamind

import (
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/security"
)

// mm_members joins an account of the server to its user in this company. The
// server decides who is a member; the row is what the company needs to act on
// it: messages and computers belong to the user.

// Member is one membership as the server knows it.
type Member struct {
	Account, Email, Name string
	Role                 string // owner or creator
	Active               bool
	// SignedOut is when the person last signed out everywhere (zero: never).
	SignedOut time.Time
}

// ErrUserExists: the company has a user with that e-mail and another account.
// Joining them would hand over that user's messages, so a person must decide.
var ErrUserExists = errors.New("another user of this company has this e-mail")

func memberFind(app core.App, field, value string) (*core.Record, error) {
	return app.FindFirstRecordByData("mm_members", field, value)
}

// memberCheck: only active members get in.
func memberCheck(app core.App, user string) *omniFailure {
	member, err := memberFind(app, "user", user)
	if errors.Is(err, sql.ErrNoRows) || err == nil && member.GetString("state") != "active" {
		return omniFail("not_a_member")
	}
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	return nil
}

// membersActive are the users that memberCheck lets in, in one query: for lists.
func membersActive(app core.App) (map[string]bool, error) {
	ids := []string{}
	if err := app.DB().NewQuery("SELECT user FROM mm_members WHERE state = 'active'").Column(&ids); err != nil {
		return nil, err
	}
	active := make(map[string]bool, len(ids))
	for _, id := range ids {
		active[id] = true
	}
	return active, nil
}

func memberIsOwner(app core.App, user *core.Record) bool {
	member, err := memberFind(app, "user", user.Id)
	return err == nil && member.GetString("state") == "active" && member.GetString("role") == "owner"
}

// SetMember makes the company agree with m. Repeating it changes nothing.
func (c *Company) SetMember(m Member) error {
	closed := ""
	err := c.app.RunInTransaction(func(tx core.App) (err error) {
		closed, err = memberSet(tx, m)
		return err
	})
	if err == nil && closed != "" {
		c.events.closeOwner(closed)
	}
	return err
}

// memberSet returns the user whose access ended, if any.
func memberSet(tx core.App, m Member) (string, error) {
	member, err := memberFind(tx, "account", m.Account)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	state := "removed"
	if m.Active {
		state = "active"
	}
	var user *core.Record
	if member == nil {
		if !m.Active {
			return "", nil
		}
		if user, err = memberCreateUser(tx, m); err != nil {
			return "", err
		}
		if member, err = newRecord(tx, "mm_members"); err != nil {
			return "", err
		}
		member.Set("account", m.Account)
		member.Set("user", user.Id)
		member.Set("rev", "0")
	} else if user, err = tx.FindRecordById("users", member.GetString("user")); err != nil {
		return "", err
	}
	if user.GetString("name") != m.Name {
		user.Set("name", m.Name)
		if err := tx.Save(user); err != nil {
			return "", err
		}
	}
	if member.GetString("state") != state || member.GetString("role") != m.Role {
		rev, _ := strconv.ParseInt(member.GetString("rev"), 10, 64)
		member.Set("rev", strconv.FormatInt(rev+1, 10))
		member.Set("state", state)
		member.Set("role", m.Role)
		if err := tx.Save(member); err != nil {
			return "", err
		}
		if !m.Active {
			return user.Id, memberRemove(tx, user.Id)
		}
		if err := directoryEnsureHandle(tx, user); err != nil {
			return "", err
		}
	}
	return memberSignOut(tx, user.Id, m.SignedOut)
}

func memberCreateUser(tx core.App, m Member) (*core.Record, error) {
	_, err := tx.FindFirstRecordByFilter("users", "email:lower = {:email}", dbx.Params{"email": m.Email})
	if err == nil {
		return nil, ErrUserExists
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	user, err := newRecord(tx, "users")
	if err != nil {
		return nil, err
	}
	user.SetEmail(m.Email)
	user.SetPassword(security.RandomString(48)) // required by the collection; nothing accepts it
	user.SetVerified(true)
	// PocketBase gives one of a million names, and the name is unique.
	user.Set("username", security.RandomStringWithAlphabet(24, "abcdefghijklmnopqrstuvwxyz234567"))
	user.Set("name", m.Name)
	user.Set("role", "user")
	return user, tx.Save(user)
}

// memberSignOut revokes the computers and connectors registered up to at.
func memberSignOut(tx core.App, user string, at time.Time) (string, error) {
	if at.IsZero() {
		return "", nil
	}
	done, err := tx.DB().NewQuery(`UPDATE mm_devices SET revoked_at={:now} WHERE owner={:user} AND revoked_at='' AND created_at<={:at}`).
		Bind(dbx.Params{"user": user, "now": omniDate(time.Now()), "at": omniDate(at)}).Execute()
	if err != nil {
		return "", err
	}
	if n, err := done.RowsAffected(); err != nil || n == 0 {
		return "", err
	}
	return user, nil
}

// memberAccount is the account of a user of the company, or "".
func memberAccount(app core.App, user string) string {
	member, err := memberFind(app, "user", user)
	if err != nil {
		return ""
	}
	return member.GetString("account")
}

func memberRemove(tx core.App, user string) error {
	now := time.Now()
	if _, err := memberSignOut(tx, user, now); err != nil {
		return err
	}
	p := dbx.Params{"user": user, "now": omniDate(now)}
	for _, q := range []string{
		`DELETE FROM mm_oauth_codes WHERE owner={:user}`,
		`DELETE FROM mm_device_enrollments WHERE approving_user={:user} AND device=''`,
		`UPDATE mm_device_commands SET status='cancelled',acked_at={:now} WHERE status IN ('queued','running') AND (actor={:user} OR device IN (SELECT id FROM mm_devices WHERE owner={:user}))`,
		`UPDATE mm_operator_grants SET revoked_at={:now} WHERE actor={:user} AND revoked_at=''`,
		`UPDATE mm_agents SET closed=1,work=NULL WHERE owner={:user}`,
	} {
		if _, err := tx.DB().NewQuery(q).Bind(p).Execute(); err != nil {
			return err
		}
	}
	return nil
}

// Device is a registered computer.
type Device struct {
	ID   string `json:"device_id"`
	User string `json:"user"`
	Role string `json:"role"`
}

var sha256HexPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// CredentialHash checks the SHA-256 (lowercase hex) of a device credential.
func CredentialHash(s string) bool { return sha256HexPattern.MatchString(s) }

const devicesPerHour = 10

// AddDevice registers a computer of an active member. The computer keeps the
// credential; the company stores its hash. Repeating the call returns the same
// device, so a lost answer is safe.
func (c *Company) AddDevice(account, hash, label string) (Device, error) {
	var out Device
	err := c.app.RunInTransaction(func(tx core.App) error {
		member, err := memberFind(tx, "account", account)
		if err != nil || member.GetString("state") != "active" {
			return omniFail("not_a_member")
		}
		out.User, out.Role = member.GetString("user"), member.GetString("role")
		p := dbx.Params{"hash": hash, "owner": out.User, "cutoff": omniDate(time.Now().Add(-time.Hour))}
		first, err := tx.FindFirstRecordByData("mm_devices", "credential_hash", hash)
		if err == nil && first.GetString("owner") == out.User && first.GetString("source") == "exchange" && omniDeviceStatus(first) == "active" {
			out.ID = first.Id
			return nil
		}
		if !CredentialHash(hash) || !omniLabel(label) {
			return omniFail("invalid_request")
		}
		var used bool
		var recent int
		if err := tx.DB().NewQuery(`SELECT EXISTS(SELECT 1 FROM mm_devices WHERE credential_hash={:hash} OR previous_credential_hash={:hash})
			OR EXISTS(SELECT 1 FROM mm_device_enrollments WHERE credential_hash={:hash}),
			(SELECT count(*) FROM mm_devices WHERE owner={:owner} AND source='exchange' AND created_at>{:cutoff})`).Bind(p).Row(&used, &recent); err != nil {
			return err
		}
		if used {
			return omniFail("conflict")
		}
		if recent >= devicesPerHour {
			return omniFail("rate_limited")
		}
		device, err := registerComputer(tx, out.User, label, hash, "exchange", time.Now())
		if err != nil {
			return err
		}
		out.ID = device.Id
		return nil
	})
	return out, err
}

// Both browser enrollment and account exchange register a one-year computer.
func registerComputer(tx core.App, owner, label, hash, source string, now time.Time) (*core.Record, error) {
	device, err := newRecord(tx, "mm_devices")
	if err != nil {
		return nil, err
	}
	device.Set("owner", owner)
	device.Set("label", label)
	device.Set("credential_hash", hash)
	device.Set("source", source)
	device.Set("created_at", now)
	device.Set("expires_at", now.Add(365*24*time.Hour))
	return device, tx.Save(device)
}

// A tool runs in one transaction: what refuses it, or breaks, ends it whole.
// must and check do that from any depth; deviceWork gives the refusal back. Only
// what runs inside deviceWork may use them.
type stop struct {
	f     *omniFailure
	cause error // what broke, for the log: the caller only hears upstream_unavailable
}

type failure interface {
	comparable
	error
}

func check[E failure](err E) {
	var none E
	if err == none {
		return
	}
	if f, ok := any(err).(*omniFailure); ok {
		panic(stop{f: f})
	}
	panic(stop{omniFail("upstream_unavailable"), err})
}

func must[T any, E failure](v T, err E) T {
	check(err)
	return v
}

// deviceWork runs work in the same writer as a removal, after checking the
// member and the computer again: a removal followed at once by a rejoin must
// not let an old credential finish.
func deviceWork(s omniScope, work func(omniScope) (any, *omniFailure)) (any, *omniFailure) {
	var result any
	var refused *omniFailure
	err := s.app.RunInTransaction(func(tx core.App) (err error) {
		defer func() {
			switch p := recover().(type) {
			case nil:
			case stop:
				if p.cause != nil {
					tx.Logger().Warn("megamind tool failed", "error", p.cause)
				}
				if refused = p.f; !refused.commit {
					err = refused
				}
			default:
				panic(p)
			}
		}()
		if f := checkDeviceWrite(tx, s.user, s.device); f != nil {
			return f
		}
		s.app = tx
		if result, refused = work(s); refused != nil && !refused.commit {
			return refused
		}
		return nil
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	return result, refused
}

func checkDeviceWrite(tx core.App, user, device *core.Record) *omniFailure {
	if f := memberCheck(tx, user.Id); f != nil {
		return f
	}
	if !deviceCurrent(tx, device) {
		return omniFail("unauthenticated")
	}
	return nil
}

func deviceCurrent(tx core.App, device *core.Record) bool {
	if device == nil {
		return false
	}
	fresh, err := tx.FindRecordById("mm_devices", device.Id)
	return err == nil && omniDeviceStatus(fresh) == "active" && fresh.GetString("owner") == device.GetString("owner") && fresh.GetString("credential_hash") == device.GetString("credential_hash")
}
