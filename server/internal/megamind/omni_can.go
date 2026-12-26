package megamind

import (
	"net/http"

	"github.com/pocketbase/pocketbase/core"
)

// omniCan is the one permission rule for session control (open, close, speak,
// read a transcript, attach), for every client:
//
//   - the person's role: readonly never controls a session;
//   - target ownership: a target session or device must belong to the caller
//     (checked here when given, and again by each query that loads it), but an
//     owner may read the sessions of another (omniReadsSessionsOf);
//   - the credential: an OAuth client acts only within the operator grant the
//     person gave it (scopes only narrow); a device credential acts as its
//     owner unless the device was opted out (mm_devices.operator_off).
//
// It returns nil when allowed.
func omniCan(s omniScope, scope string, target *core.Record) *omniFailure {
	f, err := omniCanChecked(s, scope, target)
	if err != nil {
		return omniScopeMissing(scope) // an unreadable grant grants nothing
	}
	return f
}

func omniScopeMissing(scope string) *omniFailure {
	f := omniFailHint("scope_missing", "This connector has no operator grant for "+scope+". Approve it in the Megamind app (Settings > Connected apps).")
	f.Detail = map[string]any{"scope": scope}
	return f
}

// omniReadsSessionsOf: with OWNERS_READ_SESSIONS=1 the owners of the company read
// each other's conversations. Everybody reads their own.
func omniReadsSessionsOf(app core.App, reader *core.Record, owner string) bool {
	if owner == reader.Id {
		return true
	}
	other, err := app.FindRecordById("users", owner)
	return err == nil && env(app, "OWNERS_READ_SESSIONS") == "1" && memberIsOwner(app, reader) && memberIsOwner(app, other)
}

// omniReadsSession leaves out what the session's owner keeps private: a hidden
// session, and one in a project that only they see.
func omniReadsSession(s omniScope, agent *core.Record) bool {
	private, err := boardPrivateOwner(s.app, agent.GetString("project"))
	return err == nil && (private == "" || private == s.user.Id) && !agent.GetBool("hidden") &&
		omniReadsSessionsOf(s.app, s.user, agent.GetString("owner"))
}

// omniCanChecked is omniCan with a failed grant read returned as an error
// instead of a refusal.
func omniCanChecked(s omniScope, scope string, target *core.Record) (*omniFailure, error) {
	if s.user == nil || s.device == nil {
		return omniFail("unauthenticated"), nil
	}
	if s.user.GetString("role") == "readonly" {
		return omniFailHint("forbidden", "Your role is read-only; ask an admin to change it."), nil
	}
	if target != nil && target.GetString("owner") != s.user.Id && !(scope == "read" && omniReadsSession(s, target)) {
		return omniFailHint("not_your_session", "You can control only your own sessions. Use send_message to message this session instead."), nil
	}
	if s.device.GetString("source") == "oauth" {
		if granted, err := omniOperatorGranted(s, scope); err != nil || granted {
			return nil, err
		}
		return omniScopeMissing(scope), nil
	}
	if s.device.GetBool("operator_off") {
		return omniFailHint("forbidden", "Session control is turned off for this device. Turn it on in the Megamind web app (Devices)."), nil
	}
	return nil, nil
}

// PUT /devices/{id}/operator {"enabled": bool} — the owner's per-device
// opt-out of session control through that device credential. Browser login
// only: a device credential cannot turn its own control back on.
func omniDeviceOperatorRoute(e *core.RequestEvent) error {
	user, f := omniBrowserUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	var input struct {
		Enabled *bool `json:"enabled"`
	}
	if omniDecode(e, &input) != nil || input.Enabled == nil {
		return omniError(e, "invalid_request")
	}
	var out map[string]any
	err := e.App.RunInTransaction(func(tx core.App) error {
		if f := checkBrowserWrite(e, tx, user); f != nil {
			return f
		}
		r, err := tx.FindRecordById("mm_devices", e.Request.PathValue("id"))
		if err != nil || r.GetString("owner") != user.Id {
			return omniFail("not_found")
		}
		r.Set("operator_off", !*input.Enabled)
		if err := tx.Save(r); err != nil {
			return err
		}
		out = map[string]any{"id": r.Id, "operator": *input.Enabled}
		return nil
	})
	if err != nil {
		return omniDBError(e, err)
	}
	return e.JSON(http.StatusOK, out)
}
