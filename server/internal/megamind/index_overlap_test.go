//go:build testing

package megamind_test

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var indexShape = regexp.MustCompile(`(?is)^CREATE\s+(UNIQUE\s+)?INDEX\s+(?:IF NOT EXISTS\s+)?\S+\s+ON\s+\S+?\s*\((.*?)\)\s*(?:WHERE\s+(.*))?$`)

// overlap is why an index may begin as another one does.
var overlap = map[string]string{}

// Of two indexes that begin with the same columns the database takes either
// one, and a new, shorter one took the queries of a better one. The longer
// answers what the shorter does.
func TestNoIndexIsTheBeginningOfAnother(t *testing.T) {
	a := newOmniTestAPI(t)
	var rows []struct {
		Name  string `db:"name"`
		Table string `db:"on_table"`
		SQL   string `db:"made_by"`
	}
	require.NoError(t, a.app.DB().NewQuery("SELECT name, tbl_name AS on_table, sql AS made_by FROM sqlite_master WHERE type = 'index' AND sql IS NOT NULL").All(&rows))
	type index struct {
		name, table, where string
		unique             bool
		columns            []string
	}
	var all []index
	for _, r := range rows {
		m := indexShape.FindStringSubmatch(strings.TrimSpace(r.SQL))
		if !assert.NotNil(t, m, r.SQL) {
			continue
		}
		var columns []string
		for _, c := range strings.Split(m[2], ",") {
			columns = append(columns, strings.ToLower(strings.Trim(strings.TrimSpace(c), "`\"[]")))
		}
		all = append(all, index{r.Name, r.Table, strings.Join(strings.Fields(strings.ToLower(m[3])), " "), m[1] != "", columns})
	}
	require.Greater(t, len(all), 20)
	for i, short := range all {
		for j, long := range all {
			same := len(short.columns) == len(long.columns)
			if i == j || short.table != long.table || short.where != long.where || short.unique || len(short.columns) > len(long.columns) || same && !long.unique && i > j {
				continue
			}
			if slices.Equal(short.columns, long.columns[:len(short.columns)]) {
				assert.NotEmpty(t, overlap[short.name], "%s %v is the beginning of %s %v", short.name, short.columns, long.name, long.columns)
			}
		}
	}
}
