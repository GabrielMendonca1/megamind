package megamind

import (
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

const opsLimits = "\n\nDirect SSH access is reconciled at the next owners-sync until managed keys are removed. Existing direct SSH sessions and processes already detached on a VM (for example with `nohup`) are outside the removal guarantee."

func opsV1(app core.App) bool { return env(app, "OPS_V1") == "1" }
func registerCompanyOps(g *router.RouterGroup[*core.RequestEvent]) {
	g.GET("/ops", opsRead)
	g.PUT("/ops/manual", opsManual)
	g.GET("/ops/activity", opsActivityRead)
}

func companyMemberActive(app core.App, id string) *omniFailure {
	member, err := memberFind(app, "user", id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && member.GetString("state") != "active") {
		return omniFail("not_a_member")
	}
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	return nil
}
func companyActiveMember(e *core.RequestEvent) (*core.Record, *omniFailure) {
	user, _, f := omniPrincipal(e)
	if f != nil {
		return nil, f
	}
	return user, companyMemberActive(e.App, user.Id)
}
func companyWritableMember(e *core.RequestEvent) (*core.Record, *core.Record, *omniFailure) {
	user, device, f := omniPrincipal(e)
	if f != nil {
		return nil, nil, f
	}
	if user.GetString("role") == "readonly" {
		return nil, nil, omniFail("forbidden")
	}
	if f := companyMemberActive(e.App, user.Id); f != nil {
		return nil, nil, f
	}
	return user, device, nil
}
func companyWriteGuard(e *core.RequestEvent, tx core.App, user, device *core.Record) *omniFailure {
	if device != nil {
		if f := checkDeviceWrite(tx, user, device); f != nil {
			return f
		}
	} else {
		if f := checkBrowserWrite(e, tx, user); f != nil {
			return f
		}
	}
	return companyMemberActive(tx, user.Id)
}
func companyWriteFailure(e *core.RequestEvent, err error) error {
	var f *omniFailure
	if errors.As(err, &f) {
		return omniWriteError(e, f)
	}
	return omniError(e, "upstream_unavailable")
}

// opsDisabled names the switch; mm shows it.
func opsDisabled(e *core.RequestEvent) error {
	const flag = "MEGAMIND_OPS_V1"
	return e.JSON(http.StatusNotImplemented, map[string]any{"error": &omniFailure{Code: "feature_disabled",
		Message: "This company has ops_v1 turned off (" + flag + "=1 enables it).", Detail: map[string]string{"feature": "ops_v1", "flag": flag}}})
}

func opsRead(e *core.RequestEvent) error {
	if !opsV1(e.App) {
		return opsDisabled(e)
	}
	if _, f := companyActiveMember(e); f != nil {
		return omniWriteError(e, f)
	}
	var manual string
	if err := e.App.DB().NewQuery(`SELECT manual FROM mm_ops_manual WHERE id=1`).Row(&manual); err != nil {
		return omniError(e, "upstream_unavailable")
	}
	vms := stateOf(e.App).Machines
	if vms == nil {
		vms = []Machine{}
	}
	return e.JSON(200, map[string]any{"vms": vms, "manual": manual + opsLimits})
}
func opsManual(e *core.RequestEvent) error {
	if !opsV1(e.App) {
		return opsDisabled(e)
	}
	user, device, f := companyWritableMember(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	var in struct {
		Manual *string `json:"manual"`
	}
	if omniDecode(e, &in) != nil || in.Manual == nil || len(*in.Manual) > 64<<10 {
		return omniError(e, "invalid_request")
	}
	err := e.App.RunInTransaction(func(tx core.App) error {
		if f := companyWriteGuard(e, tx, user, device); f != nil {
			return f
		}
		return projectExec(tx, `UPDATE mm_ops_manual SET manual={:manual} WHERE id=1`, dbx.Params{"manual": *in.Manual})
	})
	if err != nil {
		return companyWriteFailure(e, err)
	}
	return e.JSON(200, map[string]string{"manual": *in.Manual + opsLimits})
}

type opsActivity struct {
	ID      string `json:"event_id" db:"event_id"`
	User    string `json:"user" db:"user"`
	VM      string `json:"vm" db:"vm"`
	Preview string `json:"preview" db:"preview"`
	HMAC    string `json:"hmac" db:"hmac"`
	Created string `json:"created" db:"created"`
}

// MachineCommand is one command run on a machine of the company: written before
// it starts and again when it ends.
type MachineCommand struct {
	ID        string // of this entry
	Execution string // of the command: the ID of its first entry
	User      string // of MachineUser
	Machine   string
	Command   string // whole, for the audit
	Preview   string // for the list every member reads
	HMAC      string
	Started   time.Time
	Ended     time.Time // zero in the first entry
	ExitCode  *int
}

// RecordCommand keeps c in the history of the machines. The audit is append
// only; repeating an entry changes nothing.
func (c *Company) RecordCommand(m MachineCommand) error {
	p := dbx.Params{"id": m.ID, "execution": m.Execution, "company": Tenant(c.app), "phase": "start", "user": m.User, "vm": m.Machine,
		"command": m.Command, "preview": m.Preview, "hmac": m.HMAC, "created": omniStamp(m.Started), "ended": "", "exit": m.ExitCode}
	if !m.Ended.IsZero() {
		p["phase"], p["ended"] = "finish", m.Ended.UTC().Format(time.RFC3339Nano)
	}
	return c.app.RunInTransaction(func(tx core.App) error {
		if err := projectExec(tx, `INSERT INTO mm_ops_exec_audit VALUES({:id},{:execution},{:company},{:phase},{:user},{:vm},{:command},{:created},{:ended},{:exit}) ON CONFLICT DO NOTHING`, p); err != nil {
			return err
		}
		return projectExec(tx, `INSERT INTO mm_ops_activity(event_id,user,vm,preview,hmac,created) VALUES({:id},{:user},{:vm},{:preview},{:hmac},{:created}) ON CONFLICT(event_id) DO NOTHING`, p)
	})
}
func opsActivityRead(e *core.RequestEvent) error {
	if !opsV1(e.App) {
		return opsDisabled(e)
	}
	if _, f := companyActiveMember(e); f != nil {
		return omniWriteError(e, f)
	}
	out := []opsActivity{}
	if err := e.App.DB().NewQuery(`SELECT event_id,user,vm,preview,hmac,created FROM mm_ops_activity ORDER BY created DESC,event_id DESC LIMIT 100`).All(&out); err != nil {
		return omniError(e, "upstream_unavailable")
	}
	return e.JSON(200, out)
}
