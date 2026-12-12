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
//     (checked here when given, and again by each query that loads it);
//   - the credential: an OAuth client acts only within the operator grant the
//     person gave it (scopes only narrow); a device credential acts as its
//     owner unless the device was opted out (mm_devices.operator_off).
//
// It returns nil when allowed. The failure codes are the v8 codes; the legacy
// tool names map them back to forbidden (omniLegacyCode).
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

// omniCanChecked is omniCan with a failed grant read returned as an error
// instead of a refusal.
func omniCanChecked(s omniScope, scope string, target *core.Record) (*omniFailure, error) {
	return omniCanForClient(s, scope, target, omniOperatorClientID)
}

// omniCanForClient is omniCanChecked reading the OAuth client id through
// clientID, called only for an OAuth credential, so a caller that already
// resolved the client does not read it again.
func omniCanForClient(s omniScope, scope string, target *core.Record, clientID func(omniScope) (string, error)) (*omniFailure, error) {
	if s.user == nil || s.device == nil {
		return omniFail("unauthenticated"), nil
	}
	if s.user.GetString("role") == "readonly" {
		return omniFailHint("forbidden", "Your role is read-only; ask an admin to change it."), nil
	}
	if target != nil && target.GetString("owner") != s.user.Id {
		return omniFailHint("not_your_session", "You can control only your own sessions. Use send to message this session instead."), nil
	}
	if s.device.GetString("source") == "oauth" {
		client, err := clientID(s)
		if err != nil {
			return nil, err
		}
		granted, err := omniOperatorGrantedFor(s, client, scope)
		if err != nil {
			return nil, err
		}
		if !granted {
			return omniScopeMissing(scope), nil
		}
		return nil, nil
	}
	if s.device.GetBool("operator_off") {
		return omniFailHint("forbidden", "Session control is turned off for this device. Turn it on in the Megamind web app (Devices)."), nil
	}
	return nil, nil
}

// omniCanControl is omniCan as a boolean, for listing decisions.
func omniCanControl(s omniScope, scope string) bool { return omniCan(s, scope, nil) == nil }

// omniLegacyCode keeps the closed error vocabulary of the legacy tool names
// (contract/schema/error.schema.json): a v8 code becomes the legacy code with
// the specific one in detail.reason.
func omniLegacyCode(f *omniFailure) *omniFailure {
	if f == nil {
		return nil
	}
	if legacy, ok := omniV8LegacyCodes[f.Code]; ok {
		return omniFail(legacy)
	}
	if f.Hint != "" || f.Field != "" || f.Expected != "" || f.Candidates != nil {
		// Legacy names keep {code, message, detail}; the extra guidance moves
		// into the free-form detail.
		detail := map[string]any{}
		if d, ok := f.Detail.(map[string]any); ok {
			for k, v := range d {
				detail[k] = v
			}
		}
		for k, v := range map[string]any{"field": f.Field, "expected": f.Expected, "hint": f.Hint} {
			if v != "" {
				detail[k] = v
			}
		}
		if f.Candidates != nil {
			detail["candidates"] = f.Candidates
		}
		return &omniFailure{Code: f.Code, Message: f.Message, Detail: detail}
	}
	return f
}

var omniV8LegacyCodes = map[string]string{
	"not_your_session":    "forbidden",
	"unknown_session":     "forbidden",
	"no_desktop_online":   "forbidden",
	"harness_unsupported": "forbidden",
	"scope_missing":       "forbidden",
	"area_claimed":        "conflict",
	"claim_stale":         "conflict",
	"unknown_tool":        "invalid_request",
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
		if f := directoryCheckBrowserWrite(e, tx, user); f != nil {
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
