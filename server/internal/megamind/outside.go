package megamind

import (
	"cmp"
	"errors"
	"slices"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Outside (docs/design/hive.md): what a stranger may have shaped, because it
// began with a chat, an email or an issue of theirs. It belongs to the session
// that saw such words, and from there to all it writes. The rule is held in
// three places that every path goes through, and nothing takes a mark off:
//
//   - A session is outside from the moment it saw something: mm says so with a
//     header (it read a chat), or what a tool answers it is outside (outsideSeen).
//     Of a run of a team, a worker or the hive its task is what is marked.
//   - Each new item of such a session is outside (outsideBind), and so is every
//     item that belongs to something outside.
//   - A task is outside together with all it belongs to and all that belongs to
//     it (outsideSet): one of them reads what the other wrote.

// outsideHeader is what mm sends with every tool call of a session that read a chat.
const outsideHeader = "Megamind-Outside"

func isOutside(r *core.Record) bool { return itemDataBool(r, "outside") }

// outsideShown says in the view of an item that it is outside.
func outsideShown(view map[string]any, r *core.Record) map[string]any {
	if isOutside(r) {
		view["outside"] = true
	}
	return view
}

// outsideHidden is instead of words from outside in a list, so that looking what
// there is marks nobody.
const outsideHidden = "(from outside: reading it makes this session outside too)"

// sessionOutside: this session saw words from outside.
func sessionOutside(app core.App, session string) (yes bool, err error) {
	if session == "" {
		return false, nil
	}
	err = app.DB().NewQuery(`SELECT EXISTS (SELECT 1 FROM outside_sessions WHERE session = {:s})
 OR EXISTS (SELECT 1 FROM items r JOIN items t ON t.id = json_extract(r.data, '$.task') WHERE r.to_session = {:s} AND r.kind = 'ask' AND r.client_id LIKE 'open:%' AND json_extract(t.data, '$.outside') = 1)`).
		Bind(dbx.Params{"s": session}).Row(&yes)
	return yes, err
}

func sessionOutsideSet(tx core.App, session string) error {
	run, err := teamRunOf(tx, session)
	if err != nil {
		return err
	}
	if run != nil {
		return outsideSet(tx, itemDataString(run, "task"))
	}
	_, err = tx.DB().NewQuery("INSERT INTO outside_sessions (session) VALUES ({:s}) ON CONFLICT DO NOTHING").Bind(dbx.Params{"s": session}).Execute()
	return err
}

// outsideCaller marks the session that calls.
func outsideCaller(s omniScope) error {
	session, f := omniCallerSession(s)
	if f != nil {
		return f
	}
	if a, err := sessionFind(s.app, session); ifFound(err) != nil {
		return err
	} else if err == nil && !s.ownsSession(a) {
		return omniFail("forbidden")
	} else if err == nil && omniChatIsDesktop(a) {
		return nil // the App of the person, which is no Agent
	}
	return sessionOutsideSet(s.app, session)
}

// outsideSeen marks the session that gets payload, when there is something from
// outside in it. Without that it does not get it.
func outsideSeen(s omniScope, payload any) *omniFailure {
	if !outsideIn(payload) {
		return nil
	}
	_, f := deviceWork(s, func(s omniScope) (any, *omniFailure) {
		check(outsideCaller(s))
		return nil, nil
	})
	return f
}

// outsideIn: every view of an item says "outside" when it is (outsideShown).
func outsideIn(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		if v["outside"] == true {
			return true
		}
		for _, in := range v {
			if outsideIn(in) {
				return true
			}
		}
	case []map[string]any:
		return slices.ContainsFunc(v, func(in map[string]any) bool { return outsideIn(in) })
	case []any:
		return slices.ContainsFunc(v, outsideIn)
	}
	return false
}

// outsideSet marks an ask of the board, or the one a note is under, with the
// whole tree of tasks it is in, and the signals of those.
func outsideSet(tx core.App, id string) error {
	const tree = `WITH RECURSIVE up(id) AS (SELECT {:id} UNION
  SELECT CASE i.kind WHEN 'note' THEN i.thread ELSE json_extract(i.data, '$.parent') END FROM up JOIN items i ON i.id = up.id WHERE i.place IN ('board','approval')),
 tree(id) AS (SELECT id FROM up WHERE id != '' UNION SELECT c.id FROM tree JOIN items c ON c.kind = 'ask' AND c.place IN ('board','approval') AND json_extract(c.data, '$.parent') = tree.id)
 SELECT id FROM tree`
	_, err := tx.DB().NewQuery("UPDATE items SET data = json_set(data, '$.outside', json('true')) WHERE kind = 'ask' AND json_extract(data, '$.outside') IS NULL AND id IN (" + tree + ")").Bind(dbx.Params{"id": id}).Execute()
	_, signalsErr := tx.DB().NewQuery("UPDATE signals SET outside = 1 WHERE outside = 0 AND task IN (" + tree + ")").Bind(dbx.Params{"id": id}).Execute()
	return errors.Join(err, signalsErr)
}

// outsideFrom: whoever wrote the new item r, or what it belongs to, is outside.
func outsideFrom(app core.App, r *core.Record) (bool, error) {
	if yes, err := sessionOutside(app, r.GetString("from_session")); err != nil || yes {
		return yes, err
	}
	data, of := itemData(r), []string{}
	for _, k := range []string{"parent", "work", "undoes"} {
		of = append(of, omniArgString(data, k))
	}
	if r.GetString("place") == boardPlace || data["board"] == true || data["update"] != nil { // a post's thread, a word about a post, an answer
		of = append(of, r.GetString("thread"))
	}
	for _, id := range of {
		if id == "" {
			continue
		}
		if item, err := itemFind(app, id); ifFound(err) != nil {
			return false, err
		} else if err == nil && isOutside(item) {
			return true, nil
		}
	}
	return false, nil
}

func outsideBind(app core.App) {
	saved := func(e *core.RecordEvent, was, is bool) error {
		if is {
			itemSetData(e.Record, "outside", true)
		}
		if err := e.Next(); err != nil || was || !is || e.Record.GetString("place") != boardPlace && e.Record.GetString("place") != approvalPlace {
			return err
		}
		return outsideSet(e.App, e.Record.Id)
	}
	app.OnRecordCreate(omniItems).BindFunc(func(e *core.RecordEvent) error {
		is, err := isOutside(e.Record), error(nil)
		if !is {
			is, err = outsideFrom(e.App, e.Record)
		}
		if err != nil {
			return err
		}
		return saved(e, false, is)
	})
	app.OnRecordUpdate(omniItems).BindFunc(func(e *core.RecordEvent) error {
		if e.Record.GetString("kind") != itemAsk {
			return e.Next()
		}
		// Who saves it may have read it before it was marked.
		var was bool
		if err := e.App.DB().NewQuery("SELECT COALESCE(json_extract(data, '$.outside'), 0) FROM items WHERE id = {:id}").Bind(dbx.Params{"id": e.Record.Id}).Row(&was); err != nil {
			return err
		}
		return saved(e, was, was || isOutside(e.Record))
	})
}

// outsideAny: one of the items is outside. An id that is "" or gone is none.
func outsideAny(app core.App, ids ...string) (yes bool, err error) {
	for _, id := range ids {
		r, findErr := itemFind(app, id)
		if err = cmp.Or(err, ifFound(findErr)); findErr == nil && isOutside(r) {
			yes = true
		}
	}
	return yes, err
}
