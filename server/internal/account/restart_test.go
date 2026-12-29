package account

import (
	"fmt"
	"slices"
	"testing"
)

// The schema runs at every start. A statement that repairs old rows once also
// changes the rows of today, at every deploy: one signed every agent out.
func TestAStartChangesNoRow(t *testing.T) {
	f := newFixture(t)
	owner := f.signIn(t, founderEmail)
	f.company(t, "acme", owner, nil)
	f.authenticate(t, owner, appClient, loopback)
	exec(f.s.db, `INSERT INTO families(id,account,client) SELECT 'family-of-an-agent', id, 'an-agent' FROM accounts LIMIT 1`)
	rows := func() (out []string) {
		for _, table := range texts(f.s.readDB, `SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'`) {
			all, err := f.s.readDB.Query(`SELECT * FROM "` + table + `"`)
			if err != nil {
				t.Fatal(err)
			}
			columns, _ := all.Columns()
			for all.Next() {
				values := make([]any, len(columns))
				for i := range values {
					values[i] = new(any)
				}
				if err := all.Scan(values...); err != nil {
					t.Fatal(err)
				}
				row := table
				for i, v := range values {
					row += fmt.Sprintf(" %s=%v", columns[i], *v.(*any))
				}
				out = append(out, row)
			}
			if err := all.Err(); err != nil {
				t.Fatal(err)
			}
			all.Close()
		}
		slices.Sort(out)
		return out
	}
	before := rows()
	f.restart(t)
	after := rows()
	if len(before) < 5 {
		t.Fatalf("only %d rows", len(before))
	}
	for _, row := range before {
		if !slices.Contains(after, row) {
			t.Errorf("the start changed or took away: %s", row)
		}
	}
	for _, row := range after {
		if !slices.Contains(before, row) {
			t.Errorf("the start made: %s", row)
		}
	}
}
