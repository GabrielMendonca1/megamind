package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error { return omniSenderProvenanceMigration(app, true) },
		func(app core.App) error { return omniSenderProvenanceMigration(app, false) })
}

func omniSenderProvenanceMigration(app core.App, up bool) error {
	via := func(name string) core.Field {
		return &core.SelectField{Name: name, MaxSelect: 1, Values: []string{"oauth", "device"}}
	}
	owner := func(name string) core.Field {
		return &core.TextField{Name: name, Max: 64}
	}
	// No backfill: the credential used for an old item is not known.
	collections := []struct {
		name   string
		fields []core.Field
	}{
		{"mm_chat_messages", []core.Field{via("from_via"), owner("from_owner_id")}},
		{"mm_messages", []core.Field{via("from_via")}},
		{"mm_requests", []core.Field{via("from_via"), via("reply_from_via"), owner("reply_from_owner_id"), via("result_via"), owner("result_owner_id")}},
		{"mm_handoffs", []core.Field{via("from_via")}},
	}
	for _, c := range collections {
		col, err := app.FindCollectionByNameOrId(c.name)
		if err != nil {
			return err
		}
		changed := false
		for _, field := range c.fields {
			name := field.GetName()
			present := col.Fields.GetByName(name) != nil
			switch {
			case up && !present:
				col.Fields.Add(field)
				changed = true
			case !up && present:
				col.Fields.RemoveByName(name)
				changed = true
			}
		}
		if changed {
			if err := app.Save(col); err != nil {
				return err
			}
		}
	}
	return nil
}
