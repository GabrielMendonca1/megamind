package megamind

import (
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

var directoryHandleUnsafe = regexp.MustCompile(`[^a-z0-9-]+`)

// directoryEnsureHandle gives a site-directory member an addressable handle.
// A directory hub has no admin to set users.handle, and an email local-part
// such as "ana.paula" is not a valid handle, so the person would have none
// ("You: @"). An explicit handle is never replaced; the candidate is the
// sanitized local-part, suffixed with -2, -3… when another user owns it.
func directoryEnsureHandle(app core.App, user *core.Record) error {
	if user.GetString("handle") != "" {
		return nil
	}
	local, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(user.Email())), "@")
	base := strings.Trim(directoryHandleUnsafe.ReplaceAllString(local, "-"), "-")
	if base == "" || base[0] < 'a' || base[0] > 'z' {
		base = "member-" + base
	}
	if len(base) > 28 {
		base = strings.TrimRight(base[:28], "-")
	}
	// Keep legacy fallback handles, but let the unique index arbitrate explicit handles.
	users := omniChatDirectoryUsers(app)
	handles := omniChatHandleIndex(app, users)
	fallback := make(map[string]bool)
	for _, other := range users {
		if other.Id != user.Id && omniChatExplicitHandle(other) == "" {
			fallback[handles[other.Id]] = true
		}
	}
	for n := 1; n <= 50; n++ {
		candidate := base
		if n > 1 {
			candidate += "-" + strconv.Itoa(n)
		}
		if !omniChatHandlePattern.MatchString(candidate) || omniChatHandleReserved(app, candidate) || fallback[candidate] {
			continue
		}
		_, err := app.DB().NewQuery(`UPDATE users SET handle = {:h} WHERE id = {:id} AND COALESCE(handle,'') = ''
			AND EXISTS (SELECT 1 FROM mm_members WHERE user = {:id} AND state = 'active')`).
			Bind(dbx.Params{"h": candidate, "id": user.Id}).Execute()
		var sqliteErr interface{ Code() int }
		const sqliteConstraintUnique = 2067
		if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqliteConstraintUnique {
			continue
		}
		return err
	}
	return nil // leave it empty rather than fail the membership sync
}

// directoryBackfillHandles gives a handle to members synced before
// directoryEnsureHandle existed (or linked to a pre-existing user). It is
// idempotent and only touches directory members without users.handle.
func directoryBackfillHandles(app core.App) {
	var ids []string
	if err := app.DB().NewQuery(`SELECT u.id FROM users u JOIN mm_members m ON m.user = u.id
		WHERE COALESCE(u.handle, '') = '' AND m.state = 'active' ORDER BY u.created`).Column(&ids); err != nil {
		return // no directory tables on this hub
	}
	for _, id := range ids {
		if err := app.RunInTransaction(func(tx core.App) error {
			user, err := tx.FindRecordById("users", id)
			if err != nil {
				return err
			}
			return directoryEnsureHandle(tx, user)
		}); err != nil {
			app.Logger().Warn("directory handle backfill", "user", id, "error", err)
		}
	}
}
