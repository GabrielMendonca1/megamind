package megamind

import (
	"database/sql"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Account login needs device prefs and inbox_open v2 as one set (contract
// §5/§8): mm syncs prefs right after login, so account login implies both.
func directoryDevicePrefsEnabled() bool {
	return os.Getenv("MEGAMIND_DEVICE_PREFS") == "1" || directoryAccountLogin()
}

type directoryDevicePrefs struct {
	AutoOpen string `json:"auto_open" db:"auto_open"`
	HomeSet  bool   `json:"home_set" db:"home_set"`
	OS       string `json:"os" db:"os"`
}

func directoryLoadDevicePrefs(app core.App, id string) (directoryDevicePrefs, bool, error) {
	var prefs directoryDevicePrefs
	err := app.DB().NewQuery(`SELECT auto_open,home_set,os FROM mm_device_prefs WHERE device={:device}`).Bind(dbx.Params{"device": id}).One(&prefs)
	if errors.Is(err, sql.ErrNoRows) {
		return directoryDevicePrefs{AutoOpen: "projects"}, false, nil
	}
	return prefs, err == nil, err
}

func (prefs directoryDevicePrefs) allows(target string) bool {
	switch prefs.AutoOpen {
	case "projects":
		return strings.HasPrefix(target, "project:")
	case "all":
		return strings.HasPrefix(target, "project:") || target == "home" && prefs.HomeSet
	default:
		return false
	}
}

func directoryPrefs(e *core.RequestEvent) error {
	if !directoryDevicePrefsEnabled() {
		return directoryFeatureDisabled(e, "device_prefs", "MEGAMIND_DEVICE_PREFS")
	}
	user, device, f := omniDeviceUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	if e.Request.Method == http.MethodGet {
		prefs, _, err := directoryLoadDevicePrefs(e.App, device.Id)
		if err != nil {
			return omniDBError(e, err)
		}
		return e.JSON(200, prefs)
	}
	if user.GetString("role") == "readonly" {
		return omniError(e, "forbidden")
	}
	var input struct {
		AutoOpen string  `json:"auto_open"`
		HomeSet  *bool   `json:"home_set"`
		OS       string  `json:"os"`
		Label    *string `json:"label"`
	}
	if omniDecode(e, &input) != nil || input.HomeSet == nil || (input.Label != nil && !omniLabel(*input.Label)) || !omniEnum("projects", "all", "off")(input.AutoOpen) || !omniEnum("darwin", "win32", "linux")(input.OS) {
		return directoryError(400, "invalid_request", "Invalid device preferences.").write(e)
	}
	err := e.App.RunInTransaction(func(tx core.App) error {
		if !directoryDeviceCurrent(tx, device) {
			return omniFail("unauthenticated")
		}
		if f := directoryCheckUser(tx, user.Id); f != nil {
			return f
		}
		if input.Label != nil && device.GetString("label") != *input.Label {
			if _, err := tx.DB().NewQuery(`UPDATE mm_devices SET label={:label} WHERE id={:id}`).Bind(dbx.Params{"id": device.Id, "label": *input.Label}).Execute(); err != nil {
				return err
			}
		}
		_, err := tx.DB().NewQuery(`INSERT INTO mm_device_prefs(device,auto_open,home_set,os,updated) VALUES ({:device},{:auto},{:home},{:os},{:now})
   ON CONFLICT(device) DO UPDATE SET auto_open=excluded.auto_open,home_set=excluded.home_set,os=excluded.os,updated=excluded.updated`).Bind(dbx.Params{"device": device.Id, "auto": input.AutoOpen, "home": *input.HomeSet, "os": input.OS, "now": omniDate(time.Now())}).Execute()
		return err
	})
	if err != nil {
		return omniDBError(e, err)
	}
	return e.JSON(200, directoryDevicePrefs{input.AutoOpen, *input.HomeSet, input.OS})
}
