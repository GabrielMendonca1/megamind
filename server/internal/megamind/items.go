package megamind

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// One table for anything said or asked (items), one for per-person delivery
// and read state (receipts), one feed (events, events.go). See
// docs/design/items.md.
//
// An item is addressed to the most specific of to_session, to_device and
// to_person; to_person always names the recipient person when there is one.
// No address means the whole place (a channel, a Space, a project board).
const omniItems = "items"

const (
	itemMessage = "message"
	itemAsk     = "ask"
	itemNote    = "note"
	itemClaim   = "claim"
	itemHandoff = "handoff"
	itemCommand = "command"
)

// The one state machine. R = the recipient, S = the sender, X = the expiry
// sweep (see itemMayTransition).
const (
	stateOpen       = "open"
	stateAccepted   = "accepted"
	stateInProgress = "in_progress"
	stateDone       = "done"
	stateFailed     = "failed"
	stateDeclined   = "declined"
	stateCancelled  = "cancelled"
	stateExpired    = "expired"
)

var itemTransitions = map[string][]string{
	stateOpen:       {stateAccepted, stateDeclined, stateInProgress, stateDone, stateFailed, stateCancelled, stateExpired},
	stateAccepted:   {stateInProgress, stateDone, stateFailed, stateCancelled, stateExpired},
	stateInProgress: {stateDone, stateFailed, stateCancelled, stateExpired},
}

// itemTerminal reports a state no transition leaves.
func itemTerminal(state string) bool {
	return state != "" && len(itemTransitions[state]) == 0
}

// itemRole is who asks for a transition.
type itemRole int

const (
	roleRecipient itemRole = iota
	roleSender
	roleSweep
)

// itemMayTransition is the one rule for every stateful kind: the recipient
// answers (accepted, declined, in_progress, done, failed), the sender
// cancels, the sweep expires. An ask answered in one call (open -> done or
// failed) carries its result.
func itemMayTransition(kind, from, to string, by itemRole, result string) (ok bool, reason string) {
	if !slices.Contains(itemTransitions[from], to) {
		if itemTerminal(from) {
			return false, "closed"
		}
		return false, "transition"
	}
	switch to {
	case stateCancelled:
		if by != roleSender {
			return false, "forbidden"
		}
	case stateExpired:
		if by != roleSweep {
			return false, "forbidden"
		}
	default:
		if by != roleRecipient {
			return false, "forbidden"
		}
	}
	if kind == itemAsk && from == stateOpen && (to == stateDone || to == stateFailed) && strings.TrimSpace(result) == "" {
		return false, "result_required"
	}
	return true, ""
}

// The wire names of a state per kind (the clients' contract keeps them).
func itemWireState(kind, state string) string {
	switch kind {
	case itemAsk:
		if state == stateOpen {
			return "sent"
		}
	case itemCommand:
		switch state {
		case stateOpen:
			return "queued"
		case stateInProgress:
			return "running"
		}
	case itemClaim:
		switch state {
		case stateOpen:
			return "live"
		case stateDone:
			return "released"
		case stateCancelled:
			return "taken_over"
		}
	}
	return state
}

func itemStateFromWire(kind, wire string) string {
	switch {
	case kind == itemAsk && wire == "sent", kind == itemCommand && wire == "queued", kind == itemClaim && wire == "live":
		return stateOpen
	case kind == itemCommand && wire == "running":
		return stateInProgress
	case kind == itemClaim && wire == "released":
		return stateDone
	case kind == itemClaim && wire == "taken_over":
		return stateCancelled
	}
	return wire
}

// --- records ---

func itemNew(app core.App, kind string) (*core.Record, error) {
	col, err := app.FindCachedCollectionByNameOrId(omniItems)
	if err != nil {
		return nil, err
	}
	r := core.NewRecord(col)
	r.Set("kind", kind)
	return r, nil
}

func itemFind(app core.App, id string) (*core.Record, error) {
	return app.FindRecordById(omniItems, id)
}

// itemFindKind loads an item of one kind; another kind is a miss.
func itemFindKind(app core.App, id string, kinds ...string) (*core.Record, error) {
	r, err := itemFind(app, id)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(kinds, r.GetString("kind")) {
		return nil, sql.ErrNoRows
	}
	return r, nil
}

// itemAddress is the item's address as the old wire spells it: session,
// device or actor (a person), and its value.
func itemAddress(r *core.Record) (kind, value string) {
	switch {
	case r.GetString("to_session") != "":
		return "session", r.GetString("to_session")
	case r.GetString("to_device") != "":
		return "device", r.GetString("to_device")
	case r.GetString("to_person") != "":
		return "actor", r.GetString("to_person")
	}
	return "", ""
}

// itemSetAddress stores an address; owner is the recipient person.
func itemSetAddress(r *core.Record, kind, value, owner string) {
	r.Set("to_session", "")
	r.Set("to_device", "")
	r.Set("to_person", owner)
	switch kind {
	case "session":
		r.Set("to_session", value)
	case "device":
		r.Set("to_device", value)
	case "actor":
		r.Set("to_person", value)
	}
}

// itemAddressSQL matches rows of alias addressed by kind to the bound param.
func itemAddressSQL(alias, kind, param string) string {
	p := alias + "."
	switch kind {
	case "session":
		return p + "to_session = {:" + param + "}"
	case "device":
		return "(" + p + "to_device = {:" + param + "} AND " + p + "to_session = '')"
	case "actor":
		return "(" + p + "to_person = {:" + param + "} AND " + p + "to_session = '' AND " + p + "to_device = '')"
	}
	return "1 = 0"
}

// itemPersonAddressed is the SQL of an item addressed to a person only.
func itemPersonAddressed(alias string) string {
	p := alias + "."
	return "(" + p + "to_person != '' AND " + p + "to_session = '' AND " + p + "to_device = '')"
}

func itemData(r *core.Record) map[string]any {
	out := map[string]any{}
	_ = json.Unmarshal([]byte(r.GetString("data")), &out)
	if out == nil {
		out = map[string]any{}
	}
	return out
}

func itemDataString(r *core.Record, key string) string {
	v, _ := itemData(r)[key].(string)
	return v
}

func itemDataBool(r *core.Record, key string) bool {
	v, _ := itemData(r)[key].(bool)
	return v
}

// itemSetData sets (or with nil removes) keys of the item's data.
func itemSetData(r *core.Record, kv ...any) {
	data := itemData(r)
	for i := 0; i+1 < len(kv); i += 2 {
		key, _ := kv[i].(string)
		if v := kv[i+1]; v == nil || v == "" || v == false {
			delete(data, key)
		} else {
			data[key] = v
		}
	}
	r.Set("data", data)
}

// itemClient is the stored idempotency key of a client request id: scoped by
// the sending session (an old per-session key) or by the person ("").
func itemClient(scope, requestID string) string {
	if requestID == "" {
		return ""
	}
	if scope == "" {
		return requestID
	}
	return scope + ":" + requestID
}

func itemByClient(app core.App, person, clientID string) (*core.Record, error) {
	if clientID == "" {
		return nil, sql.ErrNoRows
	}
	return app.FindFirstRecordByFilter(omniItems, "from_person = {:p} && client_id = {:c}", dbx.Params{"p": person, "c": clientID})
}

// itemRequestID is the client's request id of an item (the key without scope).
func itemRequestID(r *core.Record) string {
	id := r.GetString("client_id")
	if i := strings.LastIndex(id, ":"); i >= 0 {
		return id[i+1:]
	}
	return id
}

// --- receipts ---

// itemReceipt is one person's delivery state of an item.
type itemReceipt struct {
	Item       string `db:"item"`
	Person     string `db:"person"`
	Session    string `db:"session"`
	Delivered  string `db:"delivered_at"`
	Read       string `db:"read_at"`
	LeaseUntil string `db:"lease_until"`
	Generation int64  `db:"generation"`
}

// receiptEnsure creates the receipt of a recipient (session may be bound).
func receiptEnsure(app core.App, item, person, session string) error {
	if person == "" {
		return nil
	}
	_, err := app.DB().NewQuery(`INSERT INTO receipts (item, person, session) VALUES ({:item}, {:person}, {:session})
 ON CONFLICT (item, person) DO NOTHING`).Bind(dbx.Params{"item": item, "person": person, "session": session}).Execute()
	return err
}

func receiptOf(app core.App, item, person string) (itemReceipt, bool) {
	var r itemReceipt
	err := app.DB().NewQuery(`SELECT item, person, session, delivered_at, read_at, lease_until, generation FROM receipts WHERE item = {:item} AND person = {:person}`).
		Bind(dbx.Params{"item": item, "person": person}).One(&r)
	return r, err == nil
}

// receiptsOf lists every receipt of an item.
func receiptsOf(app core.App, item string) []itemReceipt {
	var rows []itemReceipt
	_ = app.DB().NewQuery(`SELECT item, person, session, delivered_at, read_at, lease_until, generation FROM receipts WHERE item = {:item} ORDER BY person`).
		Bind(dbx.Params{"item": item}).All(&rows)
	return rows
}

// receiptRead marks an item read by person (from session); delivered too.
func receiptRead(app core.App, item, person, session string, now time.Time) error {
	if person == "" {
		return nil
	}
	_, err := app.DB().NewQuery(`INSERT INTO receipts (item, person, session, delivered_at, read_at) VALUES ({:item}, {:person}, {:session}, {:now}, {:now})
 ON CONFLICT (item, person) DO UPDATE SET read_at = CASE WHEN read_at = '' THEN {:now} ELSE read_at END,
  delivered_at = CASE WHEN delivered_at = '' THEN {:now} ELSE delivered_at END,
  session = CASE WHEN read_at = '' AND {:session} != '' THEN {:session} ELSE session END`).
		Bind(dbx.Params{"item": item, "person": person, "session": session, "now": omniDate(now)}).Execute()
	return err
}

// receiptsReadAll marks every unread receipt of an item read (an answered ask,
// a superseded answer, an undeliverable item).
func receiptsReadAll(app core.App, item, session string, now time.Time) error {
	_, err := app.DB().NewQuery(`UPDATE receipts SET read_at = {:now}, delivered_at = CASE WHEN delivered_at = '' THEN {:now} ELSE delivered_at END,
  session = CASE WHEN {:session} != '' THEN {:session} ELSE session END WHERE item = {:item} AND read_at = ''`).
		Bind(dbx.Params{"item": item, "session": session, "now": omniDate(now)}).Execute()
	return err
}

// receiptDelivered stamps the first delivery of an item to person.
func receiptDelivered(app core.App, item, person string, now time.Time) error {
	_, err := app.DB().NewQuery(`UPDATE receipts SET delivered_at = {:now} WHERE item = {:item} AND person = {:person} AND delivered_at = ''`).
		Bind(dbx.Params{"item": item, "person": person, "now": omniDate(now)}).Execute()
	return err
}

// itemUnreadSQL is true while the recipient person of alias has not read it.
func itemUnreadSQL(alias string) string {
	return "EXISTS (SELECT 1 FROM receipts rc WHERE rc.item = " + alias + ".id AND rc.person = " + alias + ".to_person AND rc.read_at = '')"
}

// itemRead reports whether the recipient person read the item.
func itemRead(app core.App, r *core.Record) bool {
	rc, ok := receiptOf(app, r.Id, r.GetString("to_person"))
	return !ok || rc.Read != ""
}

var errItemNotFound = errors.New("item not found")

// itemsDeletePlace deletes every item of a place (its files and receipts too).
func itemsDeletePlace(app core.App, place string) error {
	rows, err := app.FindRecordsByFilter(omniItems, "place = {:p}", "", 0, 0, dbx.Params{"p": place})
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := app.Delete(r); err != nil {
			return err
		}
		if _, err := app.DB().NewQuery("DELETE FROM receipts WHERE item = {:id}").Bind(dbx.Params{"id": r.Id}).Execute(); err != nil {
			return err
		}
	}
	return nil
}
