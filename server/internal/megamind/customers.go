package megamind

import (
	"cmp"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
)

// Customers and leads of the company, each tied to its projects
// (docs/design/customers.md). Only the owners of the company see them, on the
// page (customers_page.go) and through their personal agents (the tool
// customers): never in the sessions of a computer.

// customerStages are in the order of the page.
var customerStages = []string{"active", "proposal", "meeting", "contact", "stopped"}

type customer struct {
	Name      string                  `db:"name" json:"name"`
	Stage     string                  `db:"stage" json:"stage"`
	Monthly   *int                    `db:"monthly" json:"monthly_brl"` // nil: not known
	Projects  types.JSONArray[string] `db:"projects" json:"projects"`
	NextStep  string                  `db:"next_step" json:"next_step"`
	NextOn    string                  `db:"next_on" json:"next_on"`
	Note      string                  `db:"note" json:"note"`
	Updated   string                  `db:"updated" json:"updated_at"`
	UpdatedBy string                  `db:"updated_by" json:"-"` // a user
}

func customersAll(app core.App) (out []customer, err error) {
	err = app.DB().NewQuery("SELECT * FROM customers ORDER BY monthly DESC, name").All(&out)
	slices.SortStableFunc(out, func(a, b customer) int {
		return cmp.Compare(slices.Index(customerStages, a.Stage), slices.Index(customerStages, b.Stage))
	})
	return out, err
}

// customerFind is the customer of that name, or nil.
func customerFind(app core.App, name string) (*customer, error) {
	var c customer
	err := app.DB().NewQuery("SELECT * FROM customers WHERE name = {:n}").Bind(dbx.Params{"n": strings.TrimSpace(name)}).One(&c)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &c, err
}

// customersMonthly adds up a stage and counts the ones without a value.
func customersMonthly(all []customer, stage string) (sum, count, unknown int) {
	for _, c := range all {
		if c.Stage != stage {
			continue
		}
		count++
		if c.Monthly == nil {
			unknown++
		} else {
			sum += *c.Monthly
		}
	}
	return
}

// customerSave writes c over the customer that was called was, or creates it.
func customerSave(tx core.App, user *core.Record, was string, c customer, now time.Time) *omniFailure {
	c.Name, c.NextStep, c.Note = strings.TrimSpace(c.Name), strings.TrimSpace(c.NextStep), strings.TrimSpace(c.Note)
	switch _, dateErr := time.Parse(time.DateOnly, c.NextOn); {
	case c.Name == "" || !omniNote(c.Name):
		return boardInvalid("name", "text, 1 to 120 characters")
	case !slices.Contains(customerStages, c.Stage):
		return boardInvalid("stage", "one of: "+strings.Join(customerStages, ", "))
	case c.Monthly != nil && (*c.Monthly < 0 || *c.Monthly > 100_000_000):
		return boardInvalid("monthly_brl", "whole reais a month")
	case c.NextOn != "" && dateErr != nil:
		return boardInvalid("next_on", "a date, YYYY-MM-DD")
	case len(c.NextStep) > 500 || !omniNoNUL(c.NextStep):
		return boardInvalid("next_step", "text up to 500 bytes")
	case len(c.Note) > 4000 || !omniNoNUL(c.Note):
		return boardInvalid("note", "text up to 4000 bytes")
	}
	if f := omniSecretScan([]any{c.Name, c.NextStep, c.Note}, nil); f != nil {
		return f
	}
	all, err := customersAll(tx)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	for _, other := range all {
		if strings.EqualFold(other.Name, was) {
			continue
		}
		if strings.EqualFold(other.Name, c.Name) {
			return boardInvalid("name", "a name no other customer has")
		}
		for _, p := range c.Projects {
			if slices.Contains(other.Projects, p) {
				return boardInvalid("projects", "projects of no other customer; "+p+" belongs to "+other.Name)
			}
		}
	}
	slices.Sort(c.Projects)
	c.Projects = slices.Compact(c.Projects)
	for _, p := range c.Projects {
		if r, err := tx.FindFirstRecordByFilter("mm_projects", "key = {:k}", dbx.Params{"k": p}); err != nil || r.GetString("private_owner") != "" {
			return boardInvalid("projects", "ids of projects from list_projects")
		}
	}
	if err := customerRemove(tx, was); err != nil {
		return omniFail("upstream_unavailable")
	}
	_, err = tx.DB().NewQuery(`INSERT INTO customers (name, stage, monthly, projects, next_step, next_on, note, updated, updated_by)
 VALUES ({:name}, {:stage}, {:monthly}, {:projects}, {:step}, {:on}, {:note}, {:now}, {:user})`).
		Bind(dbx.Params{"name": c.Name, "stage": c.Stage, "monthly": c.Monthly, "projects": c.Projects, "step": c.NextStep, "on": c.NextOn, "note": c.Note,
			"now": omniDate(now), "user": user.Id}).Execute()
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	return nil
}

func customerRemove(tx core.App, name string) error {
	_, err := tx.DB().NewQuery("DELETE FROM customers WHERE name = {:n}").Bind(dbx.Params{"n": name}).Execute()
	return err
}

// customersFor reports a caller who may use the tool: a personal agent of an
// owner of the company.
func customersFor(s omniScope) bool { return omniMCPAttach(s) && memberIsOwner(s.app, s.user) }

// omniToolCustomers lists the customers, or changes the one a names: only the
// fields it was given.
func omniToolCustomers(s omniScope, a map[string]any) (any, *omniFailure) {
	if !customersFor(s) { // again, inside the write
		return nil, omniFail("forbidden")
	}
	name := omniArgString(a, "name")
	if name == "" && len(a) > 0 {
		return nil, boardInvalid("name", "the customer to change")
	}
	if name != "" {
		old, err := customerFind(s.app, name)
		if err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		c, was := customer{Name: name}, ""
		if old != nil {
			c, was = *old, old.Name
		} else if a["stage"] == nil {
			// A name spelled another way must not become a second customer.
			return nil, boardInvalid("stage", "a stage, to add a customer; no customer has this name")
		}
		for key, field := range map[string]*string{"stage": &c.Stage, "next_step": &c.NextStep, "next_on": &c.NextOn, "note": &c.Note} {
			if v, ok := a[key].(string); ok {
				*field = v
			}
		}
		if a["monthly_brl"] != nil {
			v := omniArgInt(a, "monthly_brl", 0)
			c.Monthly = &v
		}
		if a["projects"] != nil {
			c.Projects = omniArgStrings(a, "projects")
		}
		if f := customerSave(s.app, s.user, was, c, time.Now()); f != nil {
			return nil, f
		}
	}
	all, err := customersAll(s.app)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	mrr, active, unknown := customersMonthly(all, "active")
	out := map[string]any{"mrr_brl": mrr, "active": active, "active_without_value": unknown}
	if name != "" {
		all = slices.DeleteFunc(all, func(c customer) bool { return !strings.EqualFold(c.Name, strings.TrimSpace(name)) })
	}
	items := make([]map[string]any, len(all))
	for i, c := range all {
		items[i] = map[string]any{"name": c.Name, "stage": c.Stage, "projects": []string(c.Projects), "next_step": c.NextStep, "next_on": c.NextOn, "note": c.Note, "updated_at": c.Updated}
		if c.Monthly != nil {
			items[i]["monthly_brl"] = *c.Monthly
		}
	}
	out["customers"] = items
	return out, nil
}
