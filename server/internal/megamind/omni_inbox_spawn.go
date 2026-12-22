package megamind

import (
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

// An ask for a person that no live session of theirs can take asks their
// desktop to open one in the item's project (directoryQueueInboxOpen); the
// new session says hello with open_command_id and takes the item. The minute
// sweep retries what is still waiting.

const (
	// omniSpawnSettle: a done open command blocks another for the same project
	// while its session starts.
	omniSpawnSettle = 3 * time.Minute
	// omniSpawnRetry: a failed folder is not retried within this window.
	omniSpawnRetry = time.Hour
)

// omniOAuthSelfItem is an item the owner sent to themself through their
// granted client: it needs a live session now, never a new one.
func omniOAuthSelfItem(r *core.Record) bool {
	return r.GetString("via") == "oauth" && kindIsPerson(r) && r.GetString("from_person") == r.GetString("to_person")
}

func omniCheckSelfDestination(app core.App, r *core.Record, now time.Time) *omniFailure {
	if !omniOAuthSelfItem(r) {
		return nil
	}
	target, err := itemPersonSession(app, r, r.GetString("to_person"), now)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	if target == nil {
		return &omniFailure{Code: "no_active_session", Message: "No live session can take your own request. Choose a session from list_sessions or start one with start_session first."}
	}
	return nil
}

// omniSpawnWanted: an unread open ask for a person (never a guest's, never the
// owner's own through their client).
func omniSpawnWanted(app core.App, r *core.Record) bool {
	if r.GetString("kind") != itemAsk || !kindIsPerson(r) || itemRead(app, r) {
		return false
	}
	if itemDataString(r, "from_role") == "guest" || omniOAuthSelfItem(r) {
		return false
	}
	state := r.GetString("state")
	return state == stateOpen || state == stateAccepted
}

// omniEnsureInboxSession asks the person's desktop to open a session for an
// ask nobody can take. It returns the open command, if one was queued.
func omniEnsureInboxSession(app core.App, r *core.Record, now time.Time) (string, error) {
	if !omniSpawnWanted(app, r) {
		return "", nil
	}
	if taker, err := itemPersonSession(app, r, r.GetString("to_person"), now); err != nil || taker != nil {
		return "", err
	}
	id, _, err := directoryQueueInboxOpen(app, r, now)
	return id, err
}

func omniSpawnTitle(r *core.Record) string {
	title := strings.TrimSpace(r.GetString("title"))
	if title == "" {
		title = "Megamind"
	} else {
		title = "Megamind: " + title
	}
	if runes := []rune(title); len(runes) > 120 {
		title = string(runes[:120])
	}
	return title
}

// omniSpawnSweep retries the opens of what still waits for a session.
func omniSpawnSweep(app core.App) {
	now := time.Now()
	rows, err := app.FindRecordsByFilter(omniItems, "kind = 'ask' && to_person != '' && to_session = '' && to_device = '' && (state = 'open' || state = 'accepted')", "created", 200, 0)
	if err != nil {
		app.Logger().Warn("megamind spawn sweep failed", "error", err)
		return
	}
	for _, r := range rows {
		if err := app.RunInTransaction(func(tx core.App) error {
			_, err := omniEnsureInboxSession(tx, r, now)
			return err
		}); err != nil {
			app.Logger().Warn("megamind spawn failed", "item", r.Id, "error", err)
		}
	}
	posts, err := app.FindRecordsByFilter(omniItems, "kind = 'message' && place != '' && to_session = '' && created > {:cutoff}", "created", 200, 0,
		map[string]any{"cutoff": omniDate(now.Add(-omniPersonMaxHold))})
	if err != nil {
		return
	}
	for _, m := range posts {
		for _, rc := range receiptsOf(app, m.Id) {
			if rc.Read != "" || rc.Session != "" {
				continue
			}
			if err := app.RunInTransaction(func(tx core.App) error { return omniEnsureWakeSession(tx, m, rc.Person, now) }); err != nil {
				app.Logger().Warn("megamind spawn failed", "item", m.Id, "error", err)
			}
		}
	}
}

func omniSpawnBind(app core.App) {
	app.Cron().MustAdd("omni-inbox-spawn", "* * * * *", func() { omniSpawnSweep(app) })
}
