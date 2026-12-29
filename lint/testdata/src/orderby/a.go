package orderby

type query struct{}

func (q *query) OrderBy(...string) *query { return q }
func (q *query) Limit(int64) *query       { return q }
func (q *query) All(any) error            { return nil }

const page = ` ORDER BY m.created DESC LIMIT 5` // want `the order ends in "m.created"`

func run(string) {}

func pages(q *query, table, order string) {
	run(`SELECT * FROM a ORDER BY created LIMIT 5`) // want `the order ends in "created"`
	run(`SELECT * FROM ` + table + ` ORDER BY a.x, a.updated DESC LIMIT {:n}`) // want `the order ends in "a.updated"`
	run(`SELECT * FROM a WHERE x=(SELECT device FROM b ORDER BY coalesce(seen_at,0) LIMIT 1)`) // want `the order ends in "coalesce\(seen_at,0\)"`
	_ = q.OrderBy("created").Limit(3).All(nil) // want `the order ends in "created"`
	_ = q.OrderBy(order + " DESC").Limit(3).All(nil) // want `the order ends in`

	run(`SELECT * FROM a ORDER BY created DESC, rowid DESC LIMIT 5`)
	run(`SELECT * FROM a ORDER BY m.created, m.id LIMIT {:limit}`)
	run(`SELECT * FROM a ORDER BY created`) // every row, in any order of a tie
	run(`SELECT id, ROW_NUMBER() OVER (PARTITION BY o ORDER BY seen DESC, id) AS n FROM a LIMIT 9`)
	run(`SELECT * FROM a ORDER BY ` + order + ` LIMIT 1`) // checked where order is written
	_ = q.OrderBy("created DESC", "items.rowid DESC").Limit(3).All(nil)
	_ = q.OrderBy(order+" DESC", "id DESC").Limit(3).All(nil)
	// lint:orderby any of them will do
	run(`SELECT * FROM a ORDER BY expires_at LIMIT 200`)
}
