package megamind

import (
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

const opsLimits = "\n\nDirect SSH access is reconciled at the next owners-sync until managed keys are removed. Existing direct SSH sessions and processes already detached on a VM (for example with `nohup`) are outside the broker removal guarantee."

func opsV1() bool { return os.Getenv("MEGAMIND_OPS_V1") == "1" }
func registerCompanyOps(g *router.RouterGroup[*core.RequestEvent]) {
	g.GET("/ops", opsRead)
	g.PUT("/ops/manual", opsManual)
	g.GET("/ops/activity", opsActivityRead)
	g.GET("/broker/members", opsService(opsMembers))
	g.POST("/broker/check", opsService(opsCheck))
	g.GET("/broker/events", opsService(opsEvents))
	g.POST("/broker/activity", opsService(opsActivityWrite))
}

func companyMemberActive(app core.App, id string) *omniFailure {
	member, err := directoryFind(app, "user", id)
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
		if f := directoryCheckDeviceWrite(tx, user, device); f != nil {
			return f
		}
	} else {
		if f := directoryCheckBrowserWrite(e, tx, user); f != nil {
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

func opsService(handler func(*core.RequestEvent) error) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		token := os.Getenv("MEGAMIND_BROKER_SERVICE_TOKEN")
		if token == "" {
			return omniError(e, "not_found")
		}
		raw, ok := strings.CutPrefix(e.Request.Header.Get("Authorization"), "Bearer ")
		a, b := sha256.Sum256([]byte(raw)), sha256.Sum256([]byte(token))
		if !ok || subtle.ConstantTimeCompare(a[:], b[:]) != 1 {
			return omniError(e, "unauthenticated")
		}
		return handler(e)
	}
}

type opsMember struct {
	User  string `db:"user" json:"user"`
	State string `db:"state" json:"state"`
	Rev   int64  `db:"rev" json:"rev"`
}

var opsUserID = regexp.MustCompile(`^[a-zA-Z0-9]{15}$`)

func opsMembers(e *core.RequestEvent) error {
	rows := []opsMember{}
	if err := e.App.DB().NewQuery(`SELECT user,state,CAST(rev AS INTEGER) AS rev FROM mm_members ORDER BY user`).All(&rows); err != nil {
		return omniError(e, "upstream_unavailable")
	}
	return e.JSON(200, rows)
}
func opsCheck(e *core.RequestEvent) error {
	var in struct {
		User string `json:"user"`
	}
	if omniDecode(e, &in) != nil || !opsUserID.MatchString(in.User) {
		return omniError(e, "invalid_request")
	}
	var view struct {
		Active   bool  `db:"active" json:"active"`
		Rev      int64 `db:"rev" json:"rev"`
		Enforced bool  `db:"enforced" json:"-"`
	}
	// Single snapshot for cutover and membership. A missing settings row is
	// an availability failure, not authorization to fall back to legacy.
	err := e.App.DB().NewQuery(`SELECT enforced,COALESCE(m.state='active',0) AS active,COALESCE(CAST(m.rev AS INTEGER),0) AS rev
    FROM mm_directory_settings s LEFT JOIN mm_members m ON m.user={:user} WHERE s.id=1`).Bind(dbx.Params{"user": in.User}).One(&view)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	e.Response.Header().Set("X-Megamind-Directory-Enforced", strconv.FormatBool(view.Enforced))
	return e.JSON(200, view)
}

func opsEvents(e *core.RequestEvent) error {
	var cursor int64
	if s := e.Request.Header.Get("Last-Event-ID"); s != "" {
		var err error
		cursor, err = strconv.ParseInt(s, 10, 64)
		if err != nil || cursor < 0 {
			return omniError(e, "invalid_request")
		}
	}
	ctl := http.NewResponseController(e.Response)
	write := func(s string) error {
		_ = ctl.SetWriteDeadline(time.Now().Add(2 * time.Second))
		defer ctl.SetWriteDeadline(time.Time{})
		if _, err := io.WriteString(e.Response, s); err != nil {
			return err
		}
		return e.Flush()
	}
	e.Response.Header().Set("Content-Type", "text/event-stream")
	e.Response.Header().Set("X-Accel-Buffering", "no")
	e.Response.WriteHeader(200)
	heartbeat := time.NewTicker(time.Second)
	defer heartbeat.Stop()
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	ready := false
	for {
		var rows []struct {
			ID   int64  `db:"id"`
			User string `db:"user" json:"user"`
			Rev  int64  `db:"rev" json:"rev"`
		}
		if err := e.App.DB().NewQuery(`SELECT id,user,rev FROM mm_directory_outbox WHERE kind='member_removed' AND slug={:slug} AND id>{:id} ORDER BY id LIMIT 100`).Bind(dbx.Params{"slug": Tenant(), "id": cursor}).WithContext(e.Request.Context()).All(&rows); err != nil {
			return nil
		}
		for _, row := range rows {
			data, _ := json.Marshal(struct {
				User string `json:"user"`
				Rev  int64  `json:"rev"`
			}{row.User, row.Rev})
			if write(fmt.Sprintf("id: %d\nevent: member_removed\ndata: %s\n\n", row.ID, data)) != nil {
				return nil
			}
			cursor = row.ID
		}
		if len(rows) == 100 {
			continue
		}
		if !ready {
			if write("event: ready\ndata: {}\n\n") != nil {
				return nil
			}
			ready = true
		}
		select {
		case <-e.Request.Context().Done():
			return nil
		case <-poll.C:
		case <-heartbeat.C:
			if write(": heartbeat\n\n") != nil {
				return nil
			}
		}
	}
}

type opsVM struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

func opsVMs(e *core.RequestEvent) ([]opsVM, error) {
	out := []opsVM{}
	raw := os.Getenv("MEGAMIND_BROKER_OPS_URL")
	if raw == "" {
		return out, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery {
		return nil, errors.New("invalid broker service URL")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && ip.IsLoopback()) {
		return nil, errors.New("broker service requires HTTPS")
	}
	token := os.Getenv("MEGAMIND_BROKER_SERVICE_TOKEN")
	if token == "" {
		return nil, errors.New("broker service token missing")
	}
	req, err := http.NewRequestWithContext(e.Request.Context(), http.MethodGet, strings.TrimRight(u.String(), "/")+"/service/"+url.PathEscape(Tenant())+"/vms", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := *omniProjectsHTTP
	client.Timeout = 3 * time.Second
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, errors.New("broker VM policy unavailable")
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 256<<10)).Decode(&out); err != nil || out == nil {
		return nil, errors.New("invalid broker VM list")
	}
	return out, nil
}
func opsRead(e *core.RequestEvent) error {
	if !opsV1() {
		return directoryFeatureDisabled(e, "ops_v1", "MEGAMIND_OPS_V1")
	}
	if _, f := companyActiveMember(e); f != nil {
		return omniWriteError(e, f)
	}
	var manual string
	if err := e.App.DB().NewQuery(`SELECT manual FROM mm_ops_manual WHERE id=1`).Row(&manual); err != nil {
		return omniError(e, "upstream_unavailable")
	}
	vms, err := opsVMs(e)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	return e.JSON(200, map[string]any{"vms": vms, "manual": manual + opsLimits})
}
func opsManual(e *core.RequestEvent) error {
	if !opsV1() {
		return directoryFeatureDisabled(e, "ops_v1", "MEGAMIND_OPS_V1")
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

var opsHex = regexp.MustCompile(`^[a-f0-9]{64}$`)
var opsEventID = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,128}$`)
var opsVMID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

func opsActivityWrite(e *core.RequestEvent) error {
	var in struct {
		opsActivity
		Execution string `json:"execution_id"`
		Company   string `json:"company"`
		Phase     string `json:"phase"`
		Command   string `json:"command"`
		Ended     string `json:"ended"`
		ExitCode  *int   `json:"exit_code"`
	}
	if omniDecode(e, &in) != nil || !opsEventID.MatchString(in.ID) || !opsUserID.MatchString(in.User) || !opsHex.MatchString(in.HMAC) || len(in.Preview) > 1024 {
		return omniError(e, "invalid_request")
	}
	id, ok := strings.CutPrefix(in.VM, Tenant()+":")
	if !ok || !opsVMID.MatchString(id) {
		return omniError(e, "invalid_request")
	}
	created, err := time.Parse(time.RFC3339Nano, in.Created)
	if err != nil {
		return omniError(e, "invalid_request")
	}
	p := dbx.Params{"id": in.ID, "user": in.User, "vm": in.VM, "preview": in.Preview, "hmac": in.HMAC, "created": omniStamp(created)}
	if in.Phase == "" && (in.Execution != "" || in.Company != "" || in.Command != "" || in.Ended != "" || in.ExitCode != nil) {
		return omniError(e, "invalid_request")
	}
	if in.Phase != "" {
		if !opsEventID.MatchString(in.Execution) || in.Company != Tenant() || len(in.Command) == 0 || len(in.Command) > 64<<10 || strings.ContainsRune(in.Command, 0) {
			return omniError(e, "invalid_request")
		}
		switch in.Phase {
		case "start":
			if in.ID != in.Execution || in.Ended != "" || in.ExitCode != nil {
				return omniError(e, "invalid_request")
			}
		case "finish":
			ended, err := time.Parse(time.RFC3339Nano, in.Ended)
			if err != nil || ended.Before(created) || in.ID == in.Execution {
				return omniError(e, "invalid_request")
			}
		default:
			return omniError(e, "invalid_request")
		}
	}
	err = e.App.RunInTransaction(func(tx core.App) error {
		if in.Phase != "" {
			p["execution"], p["company"], p["phase"], p["command"], p["ended"], p["exit"] = in.Execution, in.Company, in.Phase, in.Command, in.Ended, in.ExitCode
			if err := projectExec(tx, `INSERT INTO mm_ops_exec_audit VALUES({:id},{:execution},{:company},{:phase},{:user},{:vm},{:command},{:created},{:ended},{:exit}) ON CONFLICT DO NOTHING`, p); err != nil {
				return err
			}
		}
		return projectExec(tx, `INSERT INTO mm_ops_activity(event_id,user,vm,preview,hmac,created) VALUES({:id},{:user},{:vm},{:preview},{:hmac},{:created}) ON CONFLICT(event_id) DO NOTHING`, p)
	})
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	return e.JSON(200, map[string]bool{"ok": true})
}
func opsActivityRead(e *core.RequestEvent) error {
	if !opsV1() {
		return directoryFeatureDisabled(e, "ops_v1", "MEGAMIND_OPS_V1")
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
