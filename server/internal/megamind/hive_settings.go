package megamind

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// What mm shows and changes of the hive in a terminal (docs/design/mm-app.md):
// its settings, and what each computer that runs or could run it says of itself.

var hiveLooks = []int{hiveLookMinutes, 30, 60}

const (
	hiveLookMinutes = 15
	hiveLooksText   = "15, 30 or 60"

	// What is offered while nobody chose.
	hiveModel    = "anthropic/claude-opus-5-6"
	hiveReviewer = "openai-codex/gpt-6.3-astra"

	hiveSignedFor   = 5 * time.Minute
	hiveSignedAhead = time.Minute // a clock that is a little fast

	hiveAccountsMax = 20
)

type hiveSettings struct {
	Device      string `json:"device"`
	Model       string `json:"model"`
	Reviewer    string `json:"reviewer"`
	LookMinutes int    `json:"look_minutes"`
	On          bool   `json:"on"`
}

// hiveMessage is what the chip of device signs.
func hiveMessage(company, device string, set hiveSettings, at string) []byte {
	return fmt.Appendf(nil, "megamind hive v1\n%s\n%s\n%s\n%s\n%s\n%d\n%s", company, device, set.Device, set.Model, set.Reviewer, set.LookMinutes, at)
}

// hiveSet turns the hive on or changes it from a terminal. The credential of the
// computer is not enough: it costs money, and the person's Agents have it too.
func hiveSet(s omniScope, set hiveSettings, at, signature string, now time.Time) *omniFailure {
	if !memberIsOwner(s.app, s.user) {
		return omniFailHint("forbidden", "Only an owner of the company changes the hive.")
	}
	if !set.On {
		return boardInvalid("on", "true: stop turns the hive off")
	}
	signed, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return boardInvalid("time", "when it was confirmed, RFC 3339")
	}
	if age := now.Sub(signed); age > hiveSignedFor || age < -hiveSignedAhead {
		return &omniFailure{Code: "forbidden", Message: "This confirmation is too old.", Hint: "Confirm again. If it repeats, check the clock of this computer."}
	}
	// One that was refused, or never came, is not used up: it must not undo a stop.
	if t := must(hiveFind(s.app)); t != nil && !t.Enabled && omniDate(signed) <= t.Updated {
		return &omniFailure{Code: "conflict", Message: "The hive was stopped after this confirmation.", Hint: "Confirm again."}
	}
	message := hiveMessage(Tenant(s.app), s.device.Id, set, at)
	if f := approvalSigned(s, message, signature); f != nil {
		return f
	}
	// The message and not the signature: of one signature anybody can make a second valid one.
	_, err = s.app.DB().NewQuery("DELETE FROM used_signatures WHERE until < {:now}").Bind(dbx.Params{"now": omniDate(now)}).Execute()
	check(err)
	done := must(s.app.DB().NewQuery("INSERT INTO used_signatures (message, until) VALUES ({:m}, {:until}) ON CONFLICT (message) DO NOTHING").
		Bind(dbx.Params{"m": fmt.Sprintf("%x", sha256.Sum256(message)), "until": omniDate(signed.Add(hiveSignedFor))}).Execute())
	if must(done.RowsAffected()) == 0 {
		return &omniFailure{Code: "conflict", Message: "This confirmation was used already.", Hint: "Confirm again."}
	}
	return hiveSave(s.app, s.user, set, now)
}

func hiveLook(s omniScope, minutes int, now time.Time) *omniFailure {
	if !memberIsOwner(s.app, s.user) {
		return omniFailHint("forbidden", "Only an owner of the company changes the hive.")
	}
	if !slices.Contains(hiveLooks, minutes) {
		return boardInvalid("look_minutes", hiveLooksText)
	}
	done := must(s.app.DB().NewQuery("UPDATE teams SET look_minutes = {:look}, updated = {:now} WHERE kind = 'hive'").Bind(dbx.Params{"look": minutes, "now": omniDate(now)}).Execute())
	if must(done.RowsAffected()) == 0 {
		return &omniFailure{Code: "not_found", Message: "The hive was never turned on here."}
	}
	return nil
}

// --- what a computer says of itself ---

type hiveUse struct {
	Used   float64 `json:"used"`             // percent
	Resets int64   `json:"resets,omitempty"` // Unix milliseconds
}

type hiveAccount struct {
	Name      string   `json:"name"`
	Connected bool     `json:"connected"`
	Session   *hiveUse `json:"session,omitempty"`
	Week      *hiveUse `json:"week,omitempty"`
	Allowed   *int     `json:"allowed,omitempty"` // chats a project may read
}

type hiveState struct {
	Accounts []hiveAccount `json:"accounts"`
	Projects *struct {
		On     bool `json:"on"`
		Here   int  `json:"here"`
		Failed int  `json:"failed"`
	} `json:"projects,omitempty"`
	LookedAt *time.Time `json:"looked_at,omitempty"`
}

// check leaves no room for the name of a login, an address or a chat.
func (in *hiveState) check() *omniFailure {
	if in.Accounts == nil || len(in.Accounts) > hiveAccountsMax {
		return boardInvalid("accounts", fmt.Sprintf("a list of at most %d", hiveAccountsMax))
	}
	count := func(n int) bool { return n >= 0 && n <= 1_000_000 }
	use := func(u *hiveUse) bool { return u == nil || u.Used >= 0 && u.Used <= 1000 && u.Resets >= 0 }
	for i, a := range in.Accounts {
		field := fmt.Sprintf("accounts[%d]", i)
		if !slices.Contains([]string{"github", "claude", "chatgpt", "whatsapp", "gmail"}, a.Name) {
			return boardInvalid(field+".name", "github, claude, chatgpt, whatsapp or gmail")
		}
		if !use(a.Session) || !use(a.Week) || a.Allowed != nil && !count(*a.Allowed) {
			return boardInvalid(field, "used in percent, resets in Unix milliseconds, allowed a number")
		}
	}
	if p := in.Projects; p != nil && (!count(p.Here) || !count(p.Failed)) {
		return boardInvalid("projects", "here and failed as numbers")
	}
	return nil
}

func hiveStateRoute(e *core.RequestEvent) error {
	var in hiveState
	return teamDeviceWrite(e, &in, func(tx core.App, device *core.Record) (any, *omniFailure) {
		now := time.Now()
		owner := must(tx.FindRecordById("users", device.GetString("owner")))
		t := must(hiveFind(tx))
		runs := t != nil && t.Device == device.Id && t.Owner == owner.Id
		if !runs && (!memberIsOwner(tx, owner) || hiveDesktop(tx, owner.Id, device.Id, now) == nil) {
			return nil, omniFailHint("forbidden", "Only the hive's computer says this, or one of an owner that can run it and is connected.")
		}
		if f := in.check(); f != nil {
			return nil, f
		}
		_, err := tx.DB().NewQuery("INSERT INTO hive_states (device, state, at) VALUES ({:d}, {:s}, {:now}) ON CONFLICT (device) DO UPDATE SET state = excluded.state, at = excluded.at").
			Bind(dbx.Params{"d": device.Id, "s": string(must(json.Marshal(in))), "now": omniStamp(now)}).Execute()
		check(err)
		return nil, nil
	})
}

type hiveStateShown struct {
	hiveState
	At string `json:"at"`
}

// hiveStateOf is what device said last, or nil.
func hiveStateOf(app core.App, device string) (*hiveStateShown, error) {
	var raw string
	var out hiveStateShown
	err := app.DB().NewQuery("SELECT state, at FROM hive_states WHERE device = {:d}").Bind(dbx.Params{"d": device}).Row(&raw, &out.At)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, json.Unmarshal([]byte(raw), &out.hiveState)
}

type hiveComputer struct {
	ID    string          `json:"id"`
	Label string          `json:"label"`
	Here  bool            `json:"here"` // the one that asks
	State *hiveStateShown `json:"state,omitempty"`
}

// hiveComputers are those of user that can run the hive now.
func hiveComputers(app core.App, user *core.Record, here string, now time.Time) ([]hiveComputer, error) {
	devices, err := app.FindRecordsByFilter("mm_devices", "owner = {:owner} && source != 'oauth'", "label", 0, 0, dbx.Params{"owner": user.Id})
	if err != nil {
		return nil, err
	}
	out := []hiveComputer{}
	for _, d := range devices {
		if omniDeviceStatus(d) != "active" || hiveDesktop(app, user.Id, d.Id, now) == nil {
			continue
		}
		state, err := hiveStateOf(app, d.Id)
		if err != nil {
			return nil, err
		}
		out = append(out, hiveComputer{d.Id, d.GetString("label"), d.Id == here, state})
	}
	return out, nil
}
