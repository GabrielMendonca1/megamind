package megamind

import (
	"cmp"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// The company board (docs/design/cooperation-board.md, slice 2). Every company
// has one, at the address "board". A post is an item: a task is an ask and a
// note a note, both with place "board" and no recipient. The taker of a task
// is its assignee (data.taken_by is the person), so nothing delivers, routes
// or rehomes it. A thread is flat: its entries are notes with the post as
// thread and reply_to. The notes of post_note have no place and show here too.
//
// A post with a project is seen by those who see the project (boardSees); one
// without is for the whole company. What people write here is data for whoever
// reads it, never an approval.

const companyBoardFeature = "company_board_v1"

const boardPlace = "board"

const (
	boardTakerLost = omniClaimStaleAfter // a taker without heartbeat loses the task, as a claim goes stale
	boardTaskLife  = 30 * 24 * time.Hour // an open task nobody touches
	boardOpenLimit = 100                 // open and taken tasks per person
	boardThreadMax = 200
	// A page stays under the 1 MiB that mm's proxy forwards.
	boardPageBytes = 700 << 10
)

// boardRootSQL: the posts of the board, without the entries of threads and
// the claim notes the hub writes (claims are listed on their own).
const boardRootSQL = `((items.place = 'board' AND items.kind IN ('ask','note') AND items.thread = '')
 OR (items.kind = 'note' AND items.place = '' AND COALESCE(json_extract(items.data, '$.via'), '') != 'hub'))
 AND json_extract(items.data, '$.access') IS NULL`

// boardAtSQL is the last change of a post; the notes of post_note have none.
const boardAtSQL = `(CASE WHEN items.updated = '' THEN items.created ELSE items.updated END)`

const boardTakenSQL = "state IN ('accepted','in_progress')"

// boardStates are the filters of a read. An expired task is cancelled for
// the clients: nobody took it.
var boardStates = map[string]string{
	"":      "1 = 1",
	"open":  "items.kind = 'ask' AND items.state = 'open'",
	"taken": "items.kind = 'ask' AND items." + boardTakenSQL,
	"done":  "items.kind = 'ask' AND items.state NOT IN ('open','accepted','in_progress')",
	"note":  "items.kind = 'note'",
}

func boardIs(r *core.Record) bool {
	return r.GetString("kind") == itemNote || r.GetString("kind") == itemAsk && r.GetString("place") == boardPlace
}

func boardTaken(r *core.Record) bool {
	state := r.GetString("state")
	return state == stateAccepted || state == stateInProgress
}

// --- who sees and who writes ---

// boardSeesSQL is boardSees for a query: viewer names the bound user.
func boardSeesSQL(project, viewer string) string {
	return "(" + project + " = '' OR " + project + " NOT IN (" + omniHiddenPrivateRoomsSQL(viewer) + "))"
}

func boardSees(app core.App, r *core.Record, user string) bool {
	owner, err := boardPrivateOwner(app, r.GetString("project"))
	return err == nil && (owner == "" || owner == user)
}

// boardPrivateOwner is the only person who sees the project, or "".
func boardPrivateOwner(app core.App, project string) (string, error) {
	if project == "" {
		return "", nil
	}
	r, err := projectFind(app, project)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return r.GetString("private_owner"), nil
}

// boardWriter: an active member who is not read-only.
func boardWriter(app core.App, user string) bool {
	r, f := omniCurrentUser(app, user)
	return f == nil && r.GetString("role") != "readonly"
}

func boardMiss(app core.App, id string) *omniFailure {
	f := omniLookupMiss(app, "post", id)
	f.Message, f.Hint = "No post with this id on the board.", "Call read_board."
	return f
}

// boardFind is the post id names, or the post of the thread id is in. A post
// the user may not see is missing.
func boardFind(app core.App, id, user string) (*core.Record, *omniFailure) {
	r, err := itemFindKind(app, id, itemAsk, itemNote)
	if err == nil && boardIs(r) && r.GetString("thread") != "" {
		r, err = itemFindKind(app, r.GetString("thread"), itemAsk, itemNote)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, omniFail("upstream_unavailable")
	}
	if err != nil || !boardIs(r) || !boardSees(app, r, user) {
		return nil, boardMiss(app, id)
	}
	return r, nil
}

// boardAuthor is who writes: an agent's session, or the person in the App
// (agent nil).
type boardAuthor struct {
	user, device, agent *core.Record
	// hive is set for a session of the hive: it runs with the credential of a
	// person, and nothing it writes may look like theirs.
	hive *hiveCall
}

func (a boardAuthor) name() string {
	if a.hive != nil {
		return "@" + hiveKind
	}
	return omniOwnerName(a.user)
}

func (a boardAuthor) session() string {
	if a.agent == nil {
		return ""
	}
	return a.agent.GetString("session_id")
}

func (a boardAuthor) label() string {
	if a.agent == nil {
		return ""
	}
	return a.agent.GetString("label")
}

func (a boardAuthor) sign(r *core.Record) {
	r.Set("from_person", a.user.Id)
	r.Set("from_session", a.session())
	if a.device != nil {
		r.Set("from_device", a.device.Id)
	}
	r.Set("via", omniSenderVia(a.device))
	itemSetData(r, "from_name", a.name(), "from_label", a.label())
	// Never "system", which boardMessage sets for what the hub itself says.
	kind := ""
	if a.agent == nil {
		kind = "human"
	}
	itemSetData(r, "author_kind", kind)
	if a.hive != nil {
		a.hive.mark(r)
		itemSetData(r, "from_label", nil)
		if r.GetString("kind") == itemMessage { // whoever reads it must not take it for their own word
			r.Set("from_person", "")
			r.Set("from_session", "")
			r.Set("from_device", "")
			r.Set("via", "")
			itemSetData(r, "author_kind", "system")
		}
	}
}

// --- writing ---

type boardInput struct {
	To        string `json:"to"`
	Body      string `json:"body"`
	Title     string `json:"title"`
	Ask       bool   `json:"ask"`
	Project   string `json:"project"`
	ReplyTo   string `json:"reply_to"`
	RequestID string `json:"request_id"`
	// SessionID signs an upload as one of the caller's sessions.
	SessionID string `json:"session_id"`
	// team is the team To names: the post is a task for it (teams_run.go). Of a
	// worker, To is the board or one other worker of its task.
	team string
}

func boardInvalid(field, expected string) *omniFailure {
	return omniFailField("invalid_request", field, expected, "Fix "+field+".")
}

func (in *boardInput) check() *omniFailure {
	switch {
	case !omniArgBody(in.Body):
		return boardInvalid("body", "text, 1 to 8192 bytes")
	case in.Title != "" && !omniArgTitle(in.Title):
		return boardInvalid("title", "text, 1 to 200 characters")
	case in.Project != "" && !omniArgID(in.Project):
		return boardInvalid("project", "project id")
	case in.ReplyTo != "" && !omniArgRecordID(in.ReplyTo):
		return boardInvalid("reply_to", "15-character post id")
	case in.ReplyTo != "" && in.Ask:
		return boardInvalid("ask", "a new task, without reply_to")
	case in.RequestID != "" && !omniArgUUID(in.RequestID):
		return boardInvalid("request_id", "UUID, new for each call")
	}
	return omniSecretScan([]any{in.Title, in.Body}, nil)
}

// boardSubmit posts a note, a task or a reply in a thread. It returns what it
// wrote and the post it belongs to; a repeated request_id writes nothing.
func boardSubmit(tx core.App, who boardAuthor, in boardInput, files []*omniChatAttachment) (entry, post *core.Record, replayed bool, f *omniFailure) {
	if f := in.check(); f != nil {
		return nil, nil, false, f
	}
	if !boardWriter(tx, who.user.Id) || who.agent != nil && who.agent.GetBool("hidden") {
		return nil, nil, false, omniFail("forbidden")
	}
	scope := who.session()
	if scope == "" {
		scope = boardPlace
	}
	key := itemClient(scope, in.RequestID)
	if r, err := itemByClient(tx, who.user.Id, key); err == nil {
		if r.GetString("place") != boardPlace {
			return nil, nil, false, &omniFailure{Code: "conflict", Message: "This request_id was already used for something else."}
		}
		post, f := boardFind(tx, r.Id, who.user.Id)
		return r, post, true, f
	}
	if f := omniChatCheckRate(tx, who.user.Id); f != nil {
		return nil, nil, false, f
	}
	sight, err := teamSees(tx, who.session(), who.user.Id)
	if err != nil {
		return nil, nil, false, omniFail("upstream_unavailable")
	}
	in.Project = cmp.Or(in.Project, sight.private)
	stays := func(project string) *omniFailure {
		if sight.private != "" && project != sight.private {
			return &omniFailure{Code: "forbidden", Message: "This team works in a private project: what it writes stays there."}
		}
		if !sight.sees(project) {
			return &omniFailure{Code: "forbidden", Message: "This team does not work in that project."}
		}
		return nil
	}
	now := time.Now()
	run, err := teamRunOf(tx, who.session())
	if err != nil {
		return nil, nil, false, omniFail("upstream_unavailable")
	}
	if who.hive, err = hiveOf(tx, who.session()); err != nil {
		return nil, nil, false, omniFail("upstream_unavailable")
	}
	if run != nil && itemDataString(run, "work") == "" {
		run = nil
	}
	if run != nil { // a worker tells the others of its task, and nobody else
		in.ReplyTo, in.Ask = itemDataString(run, "work"), false
	}
	kind := itemNote
	if in.Ask {
		kind = itemAsk
	}
	r, err := itemNew(tx, kind)
	if err != nil {
		return nil, nil, false, omniFail("upstream_unavailable")
	}
	who.sign(r)
	r.Set("place", boardPlace)
	r.Set("body", in.Body)
	r.Set("updated", now)
	r.Set("client_id", key)
	if !in.Ask {
		itemSetData(r, "note", "note")
	}
	omniStoreDirectAttachments(r, files)
	if in.ReplyTo != "" {
		if post, f = boardFind(tx, in.ReplyTo, who.user.Id); f != nil {
			f.Field = "reply_to"
			return nil, nil, false, f
		}
		if !sight.sees(post.GetString("project")) {
			return nil, nil, false, boardMiss(tx, in.ReplyTo)
		}
		if f := stays(post.GetString("project")); f != nil {
			return nil, nil, false, f
		}
		if who.hive != nil && (isWorkTask(post) || isTeamTask(post) && post.Id != who.hive.task.Id) {
			return nil, nil, false, omniFailHint("forbidden", "The hive writes in the threads of people's posts. A work gets correct_workers.")
		}
		if isWorkTask(post) {
			if f := workEntry(tx, post, r, run, in.To); f != nil {
				return nil, nil, false, f
			}
		}
		if f := boardEntry(tx, post, r, now); f != nil {
			return nil, nil, false, f
		}
		if run != nil {
			return r, post, false, nil // the conversation reads it when it looks
		}
		text := fmt.Sprintf("Reply on the board post %q (id %s):\n\n%s\n\nAnswer in its thread: send_message to board with reply_to %s.", boardTitle(post), post.Id, in.Body, post.Id)
		if err := boardTell(tx, post, who, text, now, post.GetString("from_session"), post.GetString("assignee")); err != nil {
			return nil, nil, false, omniFail("upstream_unavailable")
		}
		return r, post, false, teamNudge(tx, post, who, in.Body, now)
	}
	if in.Project != "" {
		if _, f := omniVisibleProject(tx, who.user, in.Project); f != nil {
			f.Field = "project"
			return nil, nil, false, f
		}
	}
	r.Set("project", in.Project)
	r.Set("title", in.Title)
	if in.Ask {
		var open int
		if err := tx.DB().NewQuery("SELECT count(*) FROM items WHERE kind = 'ask' AND place = 'board' AND from_person = {:u} AND state IN ('open','accepted','in_progress')").
			Bind(dbx.Params{"u": who.user.Id}).Row(&open); err != nil {
			return nil, nil, false, omniFail("upstream_unavailable")
		}
		if open >= boardOpenLimit {
			return nil, nil, false, &omniFailure{Code: "rate_limited", Message: "You have too many open tasks on the board; finish or cancel some."}
		}
		if in.Title == "" {
			r.Set("title", omniMCPTitle(in.Body))
		}
		r.Set("state", stateOpen)
		r.Set("expires_at", now.Add(boardTaskLife))
		if in.team != "" {
			if f := teamGive(tx, r, in.team, who); f != nil {
				return nil, nil, false, f
			}
		}
	}
	if f := stays(r.GetString("project")); f != nil {
		return nil, nil, false, f
	}
	if err := tx.Save(r); err != nil {
		return nil, nil, false, omniFail("upstream_unavailable")
	}
	boardMoved(tx, r, "")
	if in.team != "" {
		if t, err := teamFind(tx, in.team); err != nil || !t.Enabled && boardSystem(tx, r, "@"+in.team+" is off. It starts on this when an owner turns it on.", now) != nil {
			return nil, nil, false, omniFail("upstream_unavailable")
		}
		return r, r, false, teamsStepped(tx, now)
	}
	if in.Ask {
		if err := boardOffer(tx, r, now); err != nil {
			return nil, nil, false, omniFail("upstream_unavailable")
		}
	}
	return r, r, false, nil
}

// boardEntry adds r to the thread of post, which becomes the newest of the board.
func boardEntry(tx core.App, post, r *core.Record, now time.Time) *omniFailure {
	r.Set("place", boardPlace)
	r.Set("project", post.GetString("project"))
	r.Set("thread", post.Id)
	r.Set("reply_to", post.Id)
	if err := tx.Save(r); err != nil {
		return omniFail("upstream_unavailable")
	}
	if _, err := tx.DB().NewQuery("UPDATE items SET updated = {:now}, expires_at = CASE WHEN kind = 'ask' AND state = 'open' THEN {:life} ELSE expires_at END WHERE id = {:id}").
		Bind(dbx.Params{"now": omniDate(now), "life": omniDate(now.Add(boardTaskLife)), "id": post.Id}).Execute(); err != nil {
		return omniFail("upstream_unavailable")
	}
	post.Set("updated", now)
	boardChanged(tx, post)
	if err := hiveHeard(tx, post, r, now); err != nil {
		return omniFail("upstream_unavailable")
	}
	return nil
}

// boardSystem writes a notice of the hub in a thread.
func boardSystem(tx core.App, post *core.Record, text string, now time.Time) error {
	return boardSystemOf(tx, post, "", text, now)
}

// boardSystemOf is boardSystem about something of another project than the post's:
// the hive does not read it once that project is hidden.
func boardSystemOf(tx core.App, post *core.Record, project, text string, now time.Time) error {
	r, err := itemNew(tx, itemNote)
	if err != nil {
		return err
	}
	r.Set("body", text)
	itemSetData(r, "note", "system", "about", project)
	if f := boardEntry(tx, post, r, now); f != nil {
		return f
	}
	return nil
}

// boardChanged hints the streams of everyone who may see the post.
func boardChanged(app core.App, post *core.Record) {
	project := post.GetString("project")
	owner, err := boardPrivateOwner(app, project)
	if err != nil {
		return // never a guess: the next read shows it
	}
	audience := []string{"*"}
	if owner != "" {
		audience = nil
		for _, d := range omniRequestDevices(app, nil, owner) {
			audience = append(audience, "d:"+d)
		}
	}
	eventAppend(app, itemEvent{Item: post.Id, Hint: "board", Audience: audience, Data: map[string]any{"project": project}})
}

// boardMoved is boardChanged for a post that is new or has another state.
func boardMoved(app core.App, post *core.Record, was string) {
	boardChanged(app, post)
	boardEvent(app, post, was)
}

// boardEvent tells the agents that follow the board about a task that is no
// longer as it was ("" when it is new). Who may see it is decided at the read.
func boardEvent(app core.App, r *core.Record, was string) {
	state := boardState(r)
	if r.GetString("kind") != itemAsk || state == was {
		return
	}
	data := map[string]any{"task_id": r.Id, "title": omniTruncateRunes(r.GetString("title"), omniEventTitle), "state": state, "room": r.GetString("project")}
	for k, v := range map[string]string{"previous_state": was, "assignee_name": itemDataString(r, "taken_name"), "claim_session": r.GetString("assignee")} {
		if v != "" {
			data[k] = v
		}
	}
	eventAppend(app, itemEvent{Kind: "task.updated", Item: r.Id, Data: data})
}

// boardTell sends what happened to a post to sessions that take part in it,
// except the one that did it. Only a session that is still there (or the heir
// of one that ended) is told: everybody else reads the thread. who with no
// user is the hub.
func boardTell(tx core.App, post *core.Record, who boardAuthor, text string, now time.Time, sessions ...string) error {
	told := map[string]bool{"": true, who.session(): true}
	for _, session := range sessions {
		if told[session] {
			continue
		}
		told[session] = true
		to, dead, err := omniAnswerDestination(tx, session, now)
		if err != nil {
			return err
		}
		owner := omniOwnerOfAddress(tx, "session", to)
		if dead || to != session && told[to] || !boardWriter(tx, owner) || !boardSees(tx, post, owner) {
			continue
		}
		told[to] = true
		m, err := boardMessage(tx, post, to, owner, text, now.Add(omniMessageTTL))
		if err != nil {
			return err
		}
		if who.user != nil {
			who.sign(m)
		}
		if err := tx.Save(m); err != nil {
			return err
		}
		if err := itemCreated(tx, m, now); err != nil {
			return err
		}
	}
	return nil
}

// boardMessage is an unsaved message of the hub to a session about a post.
// reply_to leads an answer to it back to the thread (omniV8Send).
func boardMessage(tx core.App, post *core.Record, session, owner, text string, expires time.Time) (*core.Record, error) {
	m, err := itemNew(tx, itemMessage)
	if err != nil {
		return nil, err
	}
	itemSetAddress(m, "session", session, owner)
	m.Set("project", post.GetString("project"))
	m.Set("reply_to", post.Id)
	m.Set("thread", post.Id)
	m.Set("body", text)
	m.Set("expires_at", expires)
	itemSetData(m, "author_kind", "system", "board", true)
	return m, nil
}

func boardTitle(post *core.Record) string {
	return omniTruncateRunes(cmp.Or(post.GetString("title"), omniMCPTitle(post.GetString("body"))), omniEventTitle)
}

// --- the life of a task ---

// boardTakenFailure names who has the task.
func boardTakenFailure(app core.App, r *core.Record, viewer string) *omniFailure {
	taker := newBoardView(app, viewer).taker(r)
	name := fmt.Sprint(taker["name"])
	if label := fmt.Sprint(taker["session_label"]); label != "" {
		name += " / " + label
	}
	return &omniFailure{Code: "already_taken", Message: name + " already has this task.", TakenBy: taker,
		Hint: "Leave it, or write in its thread: send_message to board with reply_to."}
}

func boardClosed(r *core.Record) *omniFailure {
	return omniRequestConflict(r, omniRequestHandler{}, "closed", "This task is already "+boardState(r)+".")
}

// boardTake gives an open task to who, in one conditional update: of two at
// once, one wins and the other learns who has it. A person's own take passes
// to the session of theirs that asks for it.
func boardTake(tx core.App, id string, who boardAuthor, state string, now time.Time) (*core.Record, *omniFailure) {
	r, err := itemFindKind(tx, id, itemAsk)
	if err != nil {
		return nil, boardMiss(tx, id)
	}
	if isWorkTask(r) {
		return nil, workTaskFailure()
	}
	if isTeamTask(r) {
		return nil, teamTaskFailure(r)
	}
	if r, err = boardFresh(tx, r, now); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	was := boardState(r)
	p := dbx.Params{"id": id, "me": who.user.Id, "session": who.session(), "state": state, "now": omniDate(now), "name": omniOwnerName(who.user), "label": who.label()}
	mine := "json_extract(data, '$.taken_by') = {:me} AND "
	if who.agent == nil {
		mine += "1 = 1" // the person has what their session has
		p["session"], p["label"] = r.GetString("assignee"), itemDataString(r, "taken_label")
	} else {
		mine += "assignee IN ('', {:session})"
	}
	done, err := tx.DB().NewQuery(`UPDATE items SET state = {:state}, assignee = {:session}, updated = {:now},
  data = json_set(data, '$.taken_by', {:me}, '$.taken_name', {:name}, '$.taken_label', {:label})
 WHERE id = {:id} AND kind = 'ask' AND place = 'board' AND (state = 'open' OR ` + boardTakenSQL + ` AND ` + mine + `)`).Bind(p).Execute()
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	won, err := done.RowsAffected()
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if r, err = itemFindKind(tx, id, itemAsk); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if won == 0 {
		if boardTaken(r) {
			return nil, boardTakenFailure(tx, r, who.user.Id)
		}
		return nil, boardClosed(r)
	}
	if err := boardWithdrawOffers(tx, id, who.session(), now); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	boardMoved(tx, r, was)
	return r, nil
}

// boardEnd writes the final state of a task, once: done or failed by whoever
// did it, cancelled by the poster. The poster's session gets the answer.
func boardEnd(tx core.App, r *core.Record, who boardAuthor, state, result string, now time.Time) *omniFailure {
	if itemTerminal(r.GetString("state")) {
		return boardClosed(r)
	}
	if f := omniSecretScan(result, nil); f != nil {
		return f
	}
	via := "session"
	if who.device != nil {
		via = "device"
	}
	was, taker := boardState(r), r.GetString("assignee")
	// Of the hive the answer is nobody's: never the word of whose computer it uses.
	by, session := who.user.Id, who.session()
	if who.hive != nil {
		by, session = "", ""
		itemSetData(r, "outside", isOutside(r) || isOutside(who.hive.task))
	}
	r.Set("state", state)
	r.Set("result", result)
	itemSetData(r, "reply_from_owner_id", by, "reply_from_via", omniSenderVia(who.device), "result_owner_id", by, "result_via", omniSenderVia(who.device),
		"result_session_id", session, "reply_via", via, "handled_by", by, "handled_by_name", who.name())
	if state != stateCancelled {
		// The person who ends it is who did it, not the session that had it.
		r.Set("assignee", session)
		itemSetData(r, "taken_by", who.user.Id, "taken_name", who.name(), "taken_label", who.label(), "ended_by", "reported")
	}
	if f := itemAnsweredWith(tx, r, omniRequestHandler{session: session, user: who.user, via: via, senderOwner: by, senderVia: omniSenderVia(who.device)}, nil); f != nil {
		return f
	}
	if err := boardWithdrawOffers(tx, r.Id, "", now); err != nil {
		return omniFail("upstream_unavailable")
	}
	if taker != "" && taker != r.GetString("from_session") {
		text := fmt.Sprintf("The board task you took, %q (id %s), is now %s: %s ended it. Stop working on it.", boardTitle(r), r.Id, state, who.name())
		if err := boardTell(tx, r, who, text, now, taker); err != nil {
			return omniFail("upstream_unavailable")
		}
	}
	boardMoved(tx, r, was)
	return nil
}

// boardAnswers: the answer to a board task goes to the session that posted it
// only when that session did not end the task itself and still may see it.
func boardAnswers(app core.App, ask *core.Record, by omniRequestHandler) bool {
	if itemDataString(ask, "parent") != "" { // of a worker its conversation is told by workerEnded
		return false // a team asked: its next session is told (teamSoFar)
	}
	return ask.GetString("place") != boardPlace || by.session != ask.GetString("from_session") && boardSees(app, ask, ask.GetString("from_person"))
}

// boardTakerGone says why the taker lost the task, or "".
func boardTakerGone(app core.App, r *core.Record, now time.Time) string {
	if !boardTaken(r) || isTeamTask(r) || isWorkTask(r) {
		return "" // a team sleeps between its sessions
	}
	user := itemDataString(r, "taken_by")
	switch {
	case !boardWriter(app, user):
		return "left the company"
	case !boardSees(app, r, user):
		return "does not see this project any more"
	}
	if session := r.GetString("assignee"); session != "" {
		a, err := sessionFind(app, session)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return ""
		}
		if err != nil || now.Sub(a.GetDateTime("last_seen").Time()) > boardTakerLost {
			return fmt.Sprintf("had no heartbeat for %d minutes", int(boardTakerLost.Minutes()))
		}
	}
	return ""
}

// boardFresh is the task as it is now: open again when its taker is gone, also
// before the sweep sees it.
func boardFresh(tx core.App, r *core.Record, now time.Time) (*core.Record, error) {
	gone := boardTakerGone(tx, r, now)
	if gone == "" {
		return r, nil
	}
	if err := boardReopen(tx, r, gone, now); err != nil {
		return nil, err
	}
	return itemFindKind(tx, r.Id, itemAsk)
}

// boardReopen takes the task from a taker that is gone; the thread says so.
func boardReopen(tx core.App, r *core.Record, reason string, now time.Time) error {
	// It had its chance: the next offer goes to another session.
	offers := boardOffered(r)
	if old := r.GetString("assignee"); old != "" && !slices.Contains(offers, old) {
		offers = append(offers, old)
	}
	done, err := tx.DB().NewQuery(`UPDATE items SET state = 'open', assignee = '', updated = {:now}, expires_at = {:life},
  data = json_set(json_remove(data, '$.taken_by', '$.taken_name', '$.taken_label', '$.offered_at'), '$.offers', json({:offers}))
 WHERE id = {:id} AND ` + boardTakenSQL + ` AND assignee = {:old}`).
		Bind(dbx.Params{"id": r.Id, "old": r.GetString("assignee"), "now": omniDate(now), "life": omniDate(now.Add(boardTaskLife)), "offers": jsonList(offers)}).Execute()
	if err != nil {
		return err
	}
	if n, err := done.RowsAffected(); err != nil || n == 0 {
		return err
	}
	name := cmp.Or(itemDataString(r, "taken_name"), "The person who had it")
	if label := itemDataString(r, "taken_label"); label != "" {
		name += " / " + label
	}
	if err := boardSystem(tx, r, "Open again: "+name+" "+reason+".", now); err != nil {
		return err
	}
	again, err := itemFindKind(tx, r.Id, itemAsk)
	if err == nil {
		boardEvent(tx, again, boardState(r))
	}
	return err
}

// boardExpire tells the poster and the board that nobody took a task.
func boardExpire(r *core.Record) {
	r.Set("result", fmt.Sprintf("Nobody took it in %d days.", int(boardTaskLife.Hours()/24)))
}

const (
	boardSweepSQL   = "SELECT id FROM items WHERE kind = 'ask' AND +place = 'board' AND "
	boardSweepOrder = " ORDER BY updated, id LIMIT 500"
)

// boardSweep runs every minute: tasks whose taker is gone open again, and open
// ones are offered.
func boardSweep(app core.App) {
	now := time.Now()
	itemSweep(app, "megamind board sweep", boardSweepSQL+boardTakenSQL+boardSweepOrder, dbx.Params{}, func(tx core.App, r *core.Record) error {
		if gone := boardTakerGone(tx, r, now); gone != "" {
			return boardReopen(tx, r, gone, now)
		}
		return nil
	})
	itemSweep(app, "megamind board sweep", boardSweepSQL+boardOfferDueSQL+boardSweepOrder, dbx.Params{"max": boardOfferMax, "due": omniDate(now.Add(-boardOfferWait))}, func(tx core.App, r *core.Record) error {
		return boardOffer(tx, r, now)
	})
}

// boardSettle is how long after a start the computers have to say that their
// sessions live: after a long time away every taker looks gone.
const boardSettle = 2 * time.Minute

func boardBind(app core.App) {
	started := time.Now()
	every(app, "megamind-board", "* * * * *", func() {
		if time.Since(started) >= boardSettle {
			boardSweep(app)
		}
	})
}

// --- reading ---

// boardView renders posts for one viewer.
type boardView struct {
	app    core.App
	viewer string
	names  map[string]string
}

func newBoardView(app core.App, viewer string) *boardView {
	return &boardView{app: app, viewer: viewer, names: map[string]string{}}
}

// boardTime has a fixed width, so clients compare times as text.
func boardTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func (v *boardView) name(user, stored string) string {
	name, seen := v.names[user]
	if !seen {
		if r, err := v.app.FindRecordById("users", user); err == nil {
			name = omniOwnerName(r)
		}
		v.names[user] = name
	}
	return cmp.Or(name, stored)
}

func (v *boardView) by(r *core.Record) map[string]any {
	if isHive(r) {
		return map[string]any{"id": "", "name": "@" + hiveKind, "session_label": ""}
	}
	user := r.GetString("from_person")
	if user == "" {
		return map[string]any{"id": "", "name": "Megamind", "session_label": ""}
	}
	label := itemDataString(r, "from_label")
	if session := r.GetString("from_session"); label == "" && session != "" {
		// The notes of post_note keep no label.
		if a, err := v.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s} && hidden = false", dbx.Params{"s": session}); err == nil {
			label = a.GetString("label")
		}
	}
	return map[string]any{"id": user, "name": v.name(user, itemDataString(r, "from_name")), "session_label": label}
}

func (v *boardView) taker(r *core.Record) map[string]any {
	user := itemDataString(r, "taken_by")
	name := v.name(user, itemDataString(r, "taken_name"))
	if itemDataString(r, "taken_name") == "@"+hiveKind { // no handle has an @
		user, name = "", "@"+hiveKind
	}
	return map[string]any{"id": user, "name": name,
		"session_id": omniVisibleRequestSession(v.app, r.GetString("assignee"), v.viewer), "session_label": itemDataString(r, "taken_label")}
}

func boardState(r *core.Record) string {
	switch state := r.GetString("state"); state {
	case stateAccepted, stateInProgress:
		return "taken"
	case stateExpired:
		return "cancelled"
	default:
		return state
	}
}

// post is a post as every reader gets it. A note has no state.
func (v *boardView) post(r *core.Record, replies int) map[string]any {
	at := r.GetDateTime("updated").Time()
	if at.IsZero() {
		at = r.GetDateTime("created").Time()
	}
	out := map[string]any{"id": r.Id, "kind": "task", "title": r.GetString("title"), "body": r.GetString("body"), "project": r.GetString("project"),
		"by": v.by(r), "replies": replies, "created_at": boardTime(r.GetDateTime("created").Time()), "updated_at": boardTime(at)}
	if files := omniChatAttachmentItems(r); len(files) > 0 {
		out["attachments"] = files
	}
	outsideShown(out, r)
	if r.GetString("kind") == itemNote {
		out["kind"] = cmp.Or(itemDataString(r, "note"), "note")
		return out
	}
	out["state"] = boardState(r)
	if name := teamOf(r); name != "" {
		out["team"] = name
	}
	if itemDataString(r, "taken_by") != "" {
		out["taken_by"] = v.taker(r)
	}
	if result := itemResult(r); result != "" {
		out["result"] = result
	}
	if by := itemDataString(r, "ended_by"); by != "" {
		out["ended_by"] = by
	}
	return out
}

// posts renders a page, with how many replies each one has.
func (v *boardView) posts(rows []*core.Record) ([]map[string]any, error) {
	ids := make([]any, len(rows))
	for i, r := range rows {
		ids[i] = r.Id
	}
	var counts []struct {
		ID string `db:"id"`
		N  int    `db:"n"`
	}
	if len(ids) > 0 {
		if err := v.app.DB().Select("reply_to AS id", "count(*) AS n").From(omniItems).
			Where(dbx.And(dbx.In("reply_to", ids...), dbx.NewExp("place = 'board' AND kind = 'note' AND from_person != ''"))).GroupBy("reply_to").All(&counts); err != nil {
			return nil, err
		}
	}
	replies := map[string]int{}
	for _, c := range counts {
		replies[c.ID] = c.N
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, v.post(r, replies[r.Id]))
	}
	return out, nil
}

// boardList is a page of the board, newest change first, and the cursor of
// the next one ("" at the end).
func boardList(app core.App, viewer, project, state, cursor string, limit int) ([]map[string]any, string, error) {
	where, ok := boardStates[state]
	if !ok {
		return nil, "", boardInvalid("state", "open, taken, done or note")
	}
	p := dbx.Params{"viewer": viewer}
	filter := "items.kind IN ('ask','note') AND " + boardRootSQL + " AND " + where + " AND " + boardSeesSQL("items.project", "viewer")
	if project != "" {
		filter += " AND items.project = {:project}"
		p["project"] = project
	}
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		at, id, ok := strings.Cut(string(raw), "|")
		if _, bad := time.Parse("2006-01-02 15:04:05.000Z", at); err != nil || !ok || bad != nil || !omniRecordID.MatchString(id) {
			return nil, "", boardInvalid("cursor", "next_cursor from a previous answer")
		}
		filter += " AND (" + boardAtSQL + " < {:at} OR (" + boardAtSQL + " = {:at} AND items.id < {:id}))"
		p["at"], p["id"] = at, id
	}
	var rows []*core.Record
	if err := app.RecordQuery(omniItems).Where(dbx.NewExp(filter, p)).OrderBy(boardAtSQL+" DESC", "items.id DESC").Limit(int64(limit + 1)).All(&rows); err != nil {
		return nil, "", err
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	items, err := newBoardView(app, viewer).posts(rows)
	if err != nil {
		return nil, "", err
	}
	if n := boardFits(items); n < len(items) {
		items, rows, more = items[:n], rows[:n], true
	}
	if !more {
		return items, "", nil
	}
	last := rows[len(rows)-1]
	at := last.GetDateTime("updated").Time()
	if at.IsZero() {
		at = last.GetDateTime("created").Time()
	}
	return items, base64.RawURLEncoding.EncodeToString([]byte(omniDate(at) + "|" + last.Id)), nil
}

// boardFits is how many of items, at least one, fit in a page.
func boardFits(items []map[string]any) int {
	size := 0
	for i, item := range items {
		raw, _ := json.Marshal(item)
		if size += len(raw); size > boardPageBytes && i > 0 {
			return i
		}
	}
	return len(items)
}

// boardThread is one post with its thread, oldest first. Of a very long one
// the newest entries are kept and thread_truncated says so.
func boardThread(app core.App, post *core.Record, viewer string) (map[string]any, error) {
	return boardThreadFor(app, post, viewer, nil)
}

// boardThreadFor is boardThread as the session of run reads it. What one worker
// wrote to another is there for the two, not for a third or another team.
func boardThreadFor(app core.App, post *core.Record, viewer string, run *core.Record) (map[string]any, error) {
	v := newBoardView(app, viewer)
	head, err := v.posts([]*core.Record{post})
	if err != nil {
		return nil, err
	}
	var rows []*core.Record
	where, p := "items.reply_to = {:id} AND items.place = 'board' AND items.kind = 'note'", dbx.Params{"id": post.Id}
	if clean, err := hiveClean(app, run); err != nil {
		return nil, err
	} else if clean {
		where += " AND json_extract(items.data, '$.outside') IS NULL"
	}
	if run != nil {
		where += " AND (json_extract(items.data, '$.to') IS NULL OR {:w} IN (json_extract(items.data, '$.to'), json_extract(items.data, '$.worker')))"
		if itemDataString(run, "run") == runWork {
			p["w"] = itemDataString(run, "task")
		} else {
			p["w"] = "" // a reviewer judges the work, not what was said about it
		}
	} else if viewer != post.GetString("from_person") {
		where += " AND json_extract(items.data, '$.to') IS NULL"
	}
	if err := app.RecordQuery(omniItems).Where(dbx.NewExp(where, p)).
		OrderBy("items.created DESC", "items.rowid DESC").Limit(boardThreadMax + 1).All(&rows); err != nil {
		return nil, err
	}
	entries := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		if run != nil && teamOf(run) == hiveKind && !hiveShows(app, itemDataString(r, "about")) {
			continue
		}
		entry := map[string]any{"id": r.Id, "by": v.by(r), "body": r.GetString("body"), "created_at": boardTime(r.GetDateTime("created").Time())}
		if outsideShown(entry, r); itemDataString(r, "note") == "system" {
			entry["kind"] = "system"
		}
		for _, k := range []string{"worker", "worker_title", "to", "to_title"} { // of a worker, and to one
			if v := itemDataString(r, k); v != "" {
				entry[k] = v
			}
		}
		if files := omniChatAttachmentItems(r); len(files) > 0 {
			entry["attachments"] = files
		}
		entries = append(entries, entry)
	}
	out := map[string]any{"post": head[0]}
	if n := min(boardFits(entries), boardThreadMax); n < len(entries) {
		entries = entries[:n]
		out["thread_truncated"] = true
	}
	slices.Reverse(entries)
	out["thread"] = entries
	return out, nil
}

// Every turn of a session reads the counts: the + keeps SQLite on the index of
// the state, away from the finished posts.
var boardCountsSQL = `SELECT COALESCE(sum(state = 'open'), 0), COALESCE(sum(` + boardTakenSQL + `), 0) FROM items
 WHERE kind = 'ask' AND +place = 'board' AND state IN ('open','accepted','in_progress') AND json_extract(data, '$.access') IS NULL AND ` + boardSeesSQL("project", "viewer")

// boardCounts are the open and taken tasks a person sees.
func boardCounts(app core.App, viewer string) (map[string]any, error) {
	var open, taken int
	err := app.DB().NewQuery(boardCountsSQL).
		Bind(dbx.Params{"viewer": viewer}).Row(&open, &taken)
	return map[string]any{"open": open, "taken": taken}, err
}
