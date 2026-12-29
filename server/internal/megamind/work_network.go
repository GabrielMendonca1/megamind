package megamind

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// The network of mm work (docs/design/live-network.md): who wrote to whom, and
// which tasks came from WhatsApp or Gmail. Counts only, never a text.

const workLinksMax = 500 // those with the most messages

// workNode is one end: a person, where they worked, and which worker of theirs.
// Without a project the person had none there, or the viewer does not see it:
// nothing tells the two apart.
type workNode struct {
	Person  string `json:"person"`
	Project string `json:"project"`
	Worker  string `json:"worker,omitempty"`
}

type workLink struct {
	From  workNode `json:"from"`
	To    workNode `json:"to"`
	Count int      `json:"count"`
	At    string   `json:"at"` // the last one, "2m"
}

// workLinksSQL reads the items the people of the company wrote since then, by
// the index of their author. Of an end, ap and bp are its project if the viewer
// sees that one. What is hidden is taken out of the rows before they are
// counted, so that neither a number nor the limit tells of it.
//
// A worker writes to another in the thread of their task. A person or a session
// writes a message or an ask, but not what Megamind says in somebody's name: a
// result (update), a word about a post (board), a notice, a session that was
// opened with a task (open:). An item for a person has the project of theirs it
// is for, one for a session is where that session is.
//
// lint:orderby the last six columns are those of the GROUP BY: no two rows share them
const workLinksSQL = `WITH seen AS (SELECT key FROM mm_projects WHERE private_owner = '' OR private_owner = {:viewer}),
sent AS (
 SELECT m.created, m.project, m.from_person AS a, IIF(m.kind = 'note', m.from_person, m.to_person) AS b,
  COALESCE(json_extract(m.data, '$.worker'), '') AS aw, COALESCE(json_extract(m.data, '$.to'), '') AS bw,
  COALESCE((SELECT key FROM seen WHERE key = IIF(m.kind = 'note', m.project, IIF(fs.hidden AND fs.owner != {:viewer}, '', fs.project))), '') AS ap,
  COALESCE((SELECT key FROM seen WHERE key = IIF(m.kind = 'note' OR m.to_session = '', m.project, IIF(ts.hidden AND ts.owner != {:viewer}, '', ts.project))), '') AS bp
 FROM users u CROSS JOIN items m ON m.from_person = u.id AND m.created >= {:since}
 LEFT JOIN mm_agents fs ON fs.session_id = m.from_session
 LEFT JOIN mm_agents ts ON ts.session_id = m.to_session
 WHERE CASE m.kind
  WHEN 'note' THEN m.place = 'board' AND json_extract(m.data, '$.worker') != '' AND json_extract(m.data, '$.to') != ''
  WHEN 'message' THEN (m.place = '' OR m.place LIKE 'dm:%') AND COALESCE(json_extract(m.data, '$.update'), json_extract(m.data, '$.board'), json_extract(m.data, '$.notice')) IS NULL
  WHEN 'ask' THEN m.place = '' AND m.client_id NOT LIKE 'open:%'
  ELSE 0 END)
SELECT a, ap, aw, b, bp, bw, count(*) AS count, max(created) AS at FROM sent
WHERE b IN (SELECT id FROM users)
 AND IIF(a = b, ap != '' AND bp != '' AND (ap != bp OR aw != bw), {:viewer} IN (a, b) OR ap != '' AND bp != '')
 AND ({:viewer} IN (a, b) OR project IN ('', 'unscoped') OR project IN (SELECT key FROM seen))
GROUP BY a, ap, aw, b, bp, bw ORDER BY count DESC, at DESC, a, ap, aw, b, bp, bw LIMIT {:max}`

// workLinks are the links the viewer may see: those between projects they see,
// and what they wrote or got themselves.
func workLinks(app core.App, viewer string, now time.Time) ([]workLink, error) {
	var rows []struct {
		A     string `db:"a"`
		AP    string `db:"ap"`
		AW    string `db:"aw"`
		B     string `db:"b"`
		BP    string `db:"bp"`
		BW    string `db:"bw"`
		Count int    `db:"count"`
		At    string `db:"at"`
	}
	err := app.DB().NewQuery(workLinksSQL).Bind(dbx.Params{"viewer": viewer, "since": omniDate(now.Add(-workWindow)), "max": workLinksMax}).All(&rows)
	if err != nil {
		return nil, err
	}
	out := []workLink{}
	for _, r := range rows {
		at, err := time.Parse("2006-01-02 15:04:05.000Z", r.At)
		if err != nil {
			return nil, err
		}
		out = append(out, workLink{workNode{r.A, r.AP, r.AW}, workNode{r.B, r.BP, r.BW}, r.Count, strings.TrimSuffix(omniV8Ago(at, now), " ago")})
	}
	return out, nil
}

type workUse struct {
	Channel string `json:"channel"`
	Project string `json:"project"`
	Person  string `json:"person"`
	Count   int    `json:"count"`
}

// workUses counts what the tasks named as their sources, the most first. tasks
// are those the viewer sees that changed in the window.
func workUses(tasks []*core.Record, now time.Time) ([]workUse, error) {
	since, count := omniDate(now.Add(-workWindow)), map[workUse]int{}
	for _, task := range tasks {
		sources, err := workSourcesOf(task)
		if err != nil {
			return nil, err
		}
		for _, s := range sources {
			if s.At >= since {
				count[workUse{Channel: s.Channel, Project: task.GetString("project"), Person: task.GetString("from_person")}]++
			}
		}
	}
	out := []workUse{}
	for u, n := range count {
		u.Count = n
		out = append(out, u)
	}
	slices.SortFunc(out, func(a, b workUse) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Project, b.Project), cmp.Compare(a.Person, b.Person), cmp.Compare(a.Channel, b.Channel))
	})
	return out, nil
}
