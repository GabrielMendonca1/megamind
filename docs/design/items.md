# One message model ("items")

## 2. The model

### 2.1 `items` (PocketBase collection — the code reads/writes records; one table for every kind)

| Field | Type | Meaning |
|---|---|---|
| `id` | PB id | — |
| `kind` | select `message, ask, note, claim, handoff, command` | what it is |
| `place` | text | where it is said: `''` = an addressed item; else the channel: `<tenant>` company channel, `dm:<a>:<b>`, `private:<owner>:<room>`, `space:<id>` |
| `project` | text | the project the item belongs to (routing scope) |
| `thread`, `reply_to` | text | root item id / parent item id |
| `from_person`, `from_session`, `from_device`, `via` | text, select `device, oauth` | author (trusted ingress) |
| `to_person`, `to_session`, `to_device` | text | addressee; the most specific non-empty one is the address (`to_session` > `to_device` > `to_person`). `to_person` is always the recipient person when there is one. All empty = the whole place |
| `title`, `body`, `parts`, `refs` | text/json | content |
| `attachments`, `attachments_meta` | file (protected, multi) / json | files and their original names, sizes, mime |
| `state` | select `open, accepted, in_progress, done, failed, declined, cancelled, expired` | `''` for plain messages, notes, handoffs |
| `result`, `assignee` | text | answer text; the session handling it (answerer, claimant, command session) |
| `expires_at`, `updated` | date | expiry; last state change |
| `client_id` | text | idempotency key, UNIQUE(`from_person`, `client_id`) when not empty |
| `data` | json | kind-specific extras that are never filtered in SQL |
| `created` | autodate | — |

### 2.2 `receipts` (raw table) — per-person delivery and read state

```
receipts(item, person, session, delivered_at, read_at, lease_until, generation, PRIMARY KEY(item, person))
```
- One row per recipient person of an item, written when the item is created (addressed items) or woken (channel mention, DM).
- `session`: the session the item is bound to (a `to_session` address, a lease holder, the session that read it).
- `lease_until` + `generation`: a read offers the item to one session for a minute (the old `mm_person_inbox` offer and the v7 intake reservation are this one thing); the cursor commits it only with the same generation (fencing).
- `read_at`: read (old `acked_at` + `handled_at`).

### 2.3 `events` (raw table) — the only feed

```
events(seq, at, kind, item, session, place, audience, data)
```
- Written in the same transaction as the change by the item store and the session store. Nothing else writes; there are no record hooks.
- `audience`: space-separated tokens: `d:<device>` (push hint to a device stream), `p:<person>` (a person's views and feed), `*` (everyone in the company).
- Readers: `GET /events` (SSE hints `{kind,id}`; kind is `data.hint`), `wait_for`/`read_inbox wait_s` (wait for a seq past the start), `megamind/events` (the broker feed; the broker's webhooks are fed from it).

### 2.5 The one state machine (every stateful kind)

| From \ to | accepted | in_progress | done | failed | declined | cancelled | expired |
|---|---|---|---|---|---|---|---|
| `open` | R | R | R (result required for an ask) | R (result required for an ask) | R | S | X |
| `accepted` | — | R | R | R | — | S | X |
| `in_progress` | — | — | R | R | — | S | X |
| terminal (`done failed declined cancelled expired`) | — | — | — | — | — | — | — |

R = the recipient (the addressed person or one of their sessions; a command's device), S = the sender, X = the expiry sweep. One call answers (open→done). Kinds: `ask` (all), `command` (open→in_progress→done/failed, S cancels), `claim` (open→done release, →cancelled takeover). `message`, `note`, `handoff` have no state.

### 2.6 The one routing function

`itemRoute(app, item, now) → (session, held, reason)`, used at send (the sender's `delivery`), at read (which items a session owns), by the minute sweep (rehome + open a session) and by push hints:
1. `to_session`: that session. If it is an agent session that ended ≥1 h ago (or an `mcp` presence), its heir: same person, same project, same kind (personal or not), live `pi/claude-code/codex`, not OAuth, pinned first, then latest input, then last seen. No heir → held; the person's desktop is asked to open one there (`inbox_open` command). Desktop and OAuth presences keep their address.
2. `to_device`: the device's live session for the item's project (or without project).
3. `to_person` only: the live lease holder; else the thread's origin session when it is the person's and live; else the person's live sessions in the item's project (home = no project) except the sender's session, pinned first, latest input, last seen; a session without input only while none of the person's other sessions has input; a personal session takes only its owner's own items. None → held (`reason` opening/not_mapped/no_device).
4. no address (a place): nobody's session; mentions/DMs get receipts and go through 3.

### 2.7 The one read path

`read_inbox` (and the aliases): (1) commit the cursor: each entry whose receipt lease is held by this session with the same generation gets `read_at`; (2) page: the reader's unread receipts and items addressed to this session, filtered by `itemRoute == this session`, oldest first; each gets a lease (generation+1 when the holder changes or the lease lapsed); (3) render per kind with the old wire shape (`message`, `request`, `request_update`, `chat`, `control`) and the one label function; (4) cursor = HMAC'd list of (id, kind, generation).

### 2.8 The one label function

`omniWithLabelFields` (author kind/name/label/session, company, project, title, reply_awaited) is applied to every item a session reads; an answer is labelled with whoever answered (G6).

## 3. Details

- `items.kind` is `message, ask, note, claim, handoff, command`; there is no `task` kind: a delegated task and an ask were one table and one behaviour (`delegate_task` stores an ask with a title), and the v7 board tasks had no writer. `held` is not a state: nothing in the hub holds an item (the 30 s hold is mm's outbox).
- `items.project` exists next to `place`: a post in a channel also carries its author's project, which routes its mentions. `from_device` exists for steer and device checks. `attachments_meta` keeps the original file names, sizes and types. `data` (JSON) holds the per-kind extras that are never filtered in SQL (display snapshots, answer provenance, steer mode, claim area, note kind).
- `client_id` is `<session>:<request_id>` for addressed items (the old idempotency was per session) and the raw request id for posts (per person), so `UNIQUE(from_person, client_id)` keeps both old guarantees.
- An answer to an ask is an item (kind `message`, `reply_to` the ask, `data.update` the state) addressed to the asking session; the newest one supersedes an unread older one. It is routed by the one routing function (G3 needs no special case). An answer to an mcp presence or the App stays put.
- `receipts.generation` fences a lease: a read leases an item to one session for a minute; the cursor commits only that generation, within the lease.
- `mm_device_commands` (operator and inbox_open commands) is **not** converted yet: it is the device control queue with its own lifecycle (available_at, transcript retention). Its creation hints go through `events`. Converting it is the next step.
- Flags: every routing flag is gone (`INBOX_ELIGIBLE_ONLY`, `COLLAB_V7`, `HIDDEN_SESSIONS`, `HUMAN_COMPOSER`, `DESKTOP_HUMAN_INGRESS`, `INBOX_HOME`); the product flags (account login, member gate, device prefs, inbox open v2, projects, ops, space sessions, link review, email code login, strict config, directory cutover) stay: they are outside the message model.
- The PB collection REST API and realtime no longer serve message rows (`items` has no list/view rules): no client used them (the web dashboard went with #43).
- The task of `start_session` is an ask too (`session_results.go`): `client_id` is `open:<command id>`, which also marks it. It is addressed to the computer until its session says hello, then to the session, with a receipt that is read from the start. `data.ended_by` says how it ended; `in_progress → in_progress` (a turn that ended) and `failed → done` (a session that was gone reports) are its own transitions, in `sessionTaskUpdate`, not in the state machine of the others.
