# One message model in the hub ("items") — design (source of truth)

Branch `simplify/5-items` from `origin/main` `eb6e873`. Worktree `/Users/biel/Projects/megamind-wt/items`.
Labels: **PROVEN** = read in the code / run; **GUESSED** = inference.

## 0. Facts that decide the design (PROVEN unless marked)

- Production hubs run the v7 routing flags (`MEGAMIND_INBOX_ELIGIBLE_ONLY=1`, `HIDDEN_SESSIONS=1`, `COLLAB_V7=1`, `INBOX_HOME`): `docs/infra/hub-arca.md:23-24`, `hub-omni.md:23-24`; megamind-ops notes "v7 flags on in prod since 11-30". The e2e `run.py:403` sets `INBOX_ELIGIBLE_ONLY=1` too. So the production read path of an mm session is v7 intake (`omni_conversation.go:431-440` → `omni_v7_intake.go:215`), with leases (`mm_inbox_intake`).
- mm sends `agent_protocol:"v7"` and the guard header on every hello (`node/internal/engine/sessions.go:699`, `node/internal/remote/http.go:195`). mm never sends `hidden`, never uses offers, `generation`, `version`, `routed` or `desktop_ack_notifies` (grep, no hit in `node/`, `broker/`).
- Unreachable writers on main (after #45):
  - v7 envelope send (`omniToolV7Send`, `args["v7"]`): `send_message` copies only `to, body, reply_to, ask, request_id, human, hold_when_offline, attachments, attachment_ids` (`omni_v8_tools.go:444`); aliases pick fixed keys (`mcp_tools.go:932`). No path passes `v7`.
  - v7 follows (`hello.follow`): `follow` is not a hello argument (`omni_gateway.go:440-449`, validated by `omniCheckArgs`). `mm_follows` has no writer → digest wakes never happen.
  - v7 board tasks (`board_state` in `mm_requests`): only written by `omniV7*` paths above and the `/compose` route.
  - `/compose` (human composer), `/approvals/{id}/decide`, `GET /inbox` (desktop MCP inbox, `desktop_ack_notifies`): no caller in mm (`node/internal/api/hub_proxy.go:52-75` allow-list, `node/internal/remote/hub.go`), control, broker, contract or e2e (grep).
  - Approvals: `approval_request` is not in the tree nor in the alias table (`mcp_tools.go:829-919`); rows were only ever created auto-approved.
- The hub HTTP routes that clients call (PROVEN by the proxy allow-list, `node/internal/remote/*.go`, `node/internal/api/person.go:23-25`, `node/internal/engine/outbox.go:510,648`, `control/*.go`, `broker/*.go`):
  `POST/GET /mcp`, `GET /events`, `POST /send`, `POST /chat`, `GET /{chat|messages|requests}/{id}/attachments/{name}`, `GET /me/requests`, `GET /me/mentions`, `POST /me/requests/{id}/reply`, `GET /chat/channels`, `GET /device/commands`, `POST /device/commands/{id}/result`, `/person/{people,conversations,conversations/{with}/messages,messages,requests,spaces...}`, `/me/operator-*`, `/telemetry`, `/devices/*`, `/me/device-prefs`, `/ops`, `/directory/*`, `/broker/*` (+ MCP method `megamind/events` used by the broker, `broker/events.go:280`).

## 1. Inventory of the old model (message-like tables, event paths)

Old objects in the hub that say "someone sends something to someone, with a state" (fields from `schema-before.tsv`):

| Old table | Fields | State | Writers | Readers |
|---|---|---|---|---|
| `mm_requests` (PB) | 49 | `status` 8 values; `board_state` 5; `notified_status`; 5 timestamps | `omni_store.go:994` create, `omni_user_requests.go:101` transition, `:73` cancel, `person_chat.go:365` app ask, `omni_gateway.go:720-760` expiry, `omni_v7_collab.go:111` (dead), `omni_v7_composer.go` (dead), `directory_members.go:549` | inbox `omni_store.go:1520-1600`, await `omni_v8_tools.go:776`, status `omni_v8_tools.go:176-320`, search `:1200`, `/me/requests` `omni_user_requests.go:206`, person conversations `person_chat.go`, events, spawn, rehome |
| `mm_messages` (PB) | 32 | timestamps | `omni_store.go:713`, steer `omni_v8_tools.go:1081`, notices `omni_claims.go:446`, operator `omni_operator.go` | inbox `omni_store.go:1500`, conversation `omni_conversation.go:551`, history, search |
| `mm_chat_messages` (PB) | 31 | — | `omni_chat.go:362` (MCP send to @/#, `/chat`, person `/messages`, space posts) | channel/DM read, `/me/mentions`, `/chat/channels`, person conversations, spaces |
| `mm_chat_wakes` (PB) | 13 | timestamps, `explicit`, `digest` | `omni_chat.go:637` | inbox `omni_chat.go:884`, ack, spawn, events |
| `mm_approvals` (PB) | 22 | `status` 4, `decision_kind`, `authority` | `omni_store.go:1198` (unreachable) | inbox decisions `omni_store.go:1580` |
| `mm_handoffs` (PB) | 12 | — | `omni_store.go:2053` (reply done/failed), bye | status, search, gateway enrich |
| `mm_board` (PB) | 10 | `kind` text | `omni_board.go:21` | `read_board` |
| `mm_claims` (PB) | 13 | `state` live/released/taken_over | `omni_claims.go:265` | `claim_area`, `read_board`, status |
| `mm_device_commands` (PB) | 16 | `status` queued/running/done/failed/cancelled | `omni_operator_commands.go`, `directory_inbox_open.go`, session start/stop/steer/read | `/device/commands`, inbox controls, wait_for |
| `mm_person_inbox` (raw) | 6 | `offered`, `lease_until` | `omni_person_inbox.go:250,277` | person winner SQL |
| `mm_inbox_intake` (raw) | 9 | reserved/committed/fenced | `omni_v7_intake.go:131,157` | person winner SQL, ack |
| `mm_inbox_notified` (raw) | 7 | — | desktop inbox | desktop inbox |
| `mm_person_ttl` (raw) | 3 | — | request create, offer | deadline renewal |
| `mm_v7_cutover`, `mm_v7_send_replays`, `mm_v7_composed`, `mm_follows` (raw) | 1/4/4/4 | — | v7 (dead) | v7 |
| `mm_event_log` + `_meta` (raw) | 12+2 | — | `omni_event_log.go:77` (5 hooks) | `megamind/events` feed (broker) |

Event mechanisms (3): in-memory SSE bus `omni_events.go` (14 `OnRecord*` hooks, kinds message/request/request_update/task/chat/control/command/approval_decision/priority/person_chat), `mm_event_log` (`omni_event_log.go`, 5 hooks), `omniWakeAll` (`omni_v8.go:192-220`, 14 hooks) for await/wait_s. Plus spawn hooks `omni_inbox_spawn.go:312-330` (3) and the enrich hook `omni_gateway.go:567`.

Status enums (8 in the hub): requests.status, board_state, approvals.status, approvals.decision_kind/authority, device_commands.status, claims.state, intake.state, notified_status.

Routing modes and flags: `omniRouting` legacy/v7/paused with the `mm_v7_cutover` latch (`omni_v7_features.go:30`); `omniV7Env` family (5 flags); `MEGAMIND_SPACE_SESSIONS`, `MEGAMIND_INBOX_HOME`, `MEGAMIND_INBOX_OPEN_V2`, `MEGAMIND_DEVICE_PREFS`, `MEGAMIND_PROJECTS_V1`, `MEGAMIND_OPS_V1`, `MEGAMIND_ACCOUNT_LOGIN`, `MEGAMIND_MEMBER_GATE`, `MEGAMIND_DIRECTORY_LINK_REVIEW`, `MEGAMIND_DIRECTORY_CUTOVER`, `MEGAMIND_STRICT_CONFIG`.

The full file:line list of every reader and writer is in §9 (generated by `/tmp/items-tools/inventory.sh`).

## 2. New model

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
| `data` | json | kind-specific extras that are never filtered in SQL (see 2.4) |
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

### 2.4 Old → new mapping

| Old | New |
|---|---|
| `mm_messages` row | `items` kind `message`, `place=''`; `to_kind/to_value` → `to_session`/`to_device`/`to_person` (+`to_person` = owner); `from_owner`→`from_person`, `from_via`→`via`; `request_id` → `client_id` = `<from_session>:<request_id>`; `reply_to`/`thread_id` (typed) → item ids; `steer_mode`, `steer_sender_device`, `private_session`, `operator_origin`, `repo_key`, `room_id` → `data`; `delivered_at/acked_at/handled_at/handled_by_session` → receipt of the recipient |
| `mm_requests` row, `board_state=''` | `items` kind `ask`; `status` `sent`→`open`, others same; `title/body/result`; `handled_by_session`→`assignee`; `result_owner_id/result_via/result_session_id/reply_from_*/handled_by/reply_via/body_provenance/browser_origin/space_id/from_role` → `data`; `acked_at`/`delivered_at` → recipient receipt; `notified_status != status` (an unread answer) → an answer item (below) |
| answer to an ask (old `request_update` inbox entry) | `items` kind `message`, `reply_to` = the ask, `to_session` = the asking session, `data.update` = the state it reports; superseded (read) when a newer answer for the same ask is created. Routed by the one routing function, so an ended asker's answer goes to the heir (G3) like any item |
| `mm_requests` row, `board_state != ''` (v7 Task) | not migrated (no writer since #45; counted in the report). **GUESSED** none exist on pilots; the migration logs the count and keeps nothing |
| `mm_chat_messages` row | `items` kind `message` with `place` = `channel`; `author*` → `from_*`; DM partner → `to_person`; `space`→ place `space:<id>`; `mentions`, `author_kind`, `author_name`, `author_label`, `room_id`, `room_routed`, `digest_woken` → `data` |
| `mm_chat_wakes` row | `receipts(item=message, person=recipient or the bound session's owner, session)`; `explicit` → `data.direct` on the item (a `to_session` address); `digest` dropped (no writer) |
| `mm_approvals` | deleted (no writer, no client) |
| `mm_handoffs` row | `items` kind `handoff`, `body`=summary, `data.branch/paths` |
| `mm_board` row | `items` kind `note`, `project`, `title`=task, `body`=text, `data.kind` |
| `mm_claims` row | `items` kind `claim`, `assignee`=session, `project`, `title`=task, `data.area/area_kind/mode/repo`, `state` live→`open`, released→`done`, taken_over→`cancelled` |
| `mm_device_commands` row | `items` kind `command`, `to_device`, `to_session`(session_id), `from_person`(actor), `state` queued→`open`, running→`in_progress`, done/failed/cancelled; `kind`→`data.action`, `args`, `result`, `oauth_client_id`, `requester_device`, `origin_session_id`, `available_at`, `transcript_purge_at` → `data`; `request_id`→`client_id` |
| `mm_person_inbox`, `mm_inbox_intake`, `mm_inbox_notified`, `mm_person_ttl` | `receipts` (lease, generation, read); per-item TTL → `data.ttl` |
| `mm_v7_cutover`, `mm_v7_send_replays`, `mm_v7_composed`, `mm_follows` | deleted |
| `mm_event_log`, `_meta`, SSE bus, `omniWakeAll` | `events` |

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

## 3. Routes and tools

| Route / tool | Today | After |
|---|---|---|
| MCP tree (22 tools, `contract/mcp-tools.json`) + aliases (`omniMCPAliases`) | many stores | same names, args and answers, on `items` |
| `megamind/events` (broker) | `mm_event_log` | `events` |
| `GET /events` | in-memory bus | `events` |
| `/send`, `/chat`, `/me/*`, `/chat/channels`, attachments, `/device/commands*`, `/person/*`, `/sessions/{id}/history` | many stores | same answers, on `items` |
| `GET /inbox`, `POST /compose`, `POST /approvals/{id}/decide` | no client | deleted |

## 4. Deleted

v7 envelope/composer/follows/collab tasks/cutover/replays (`omni_v7_send.go`, `omni_v7_composer.go`, `omni_v7_collab.go`, `omni_v7_intake.go` merged into the read path), approvals, the desktop MCP inbox (`mm_inbox_notified`, `desktop_ack_notifies`), the three event mechanisms (replaced by `events`), `board_state`, `omniRouting` and its modes, flags `MEGAMIND_INBOX_ELIGIBLE_ONLY`, `COLLAB_V7`, `HIDDEN_SESSIONS`, `HUMAN_COMPOSER` (the remaining `DESKTOP_HUMAN_INGRESS` only gates the old desktop's `human` send through the alias — decided in phase 4), 79 migrations → `0001_baseline` + the data migration.

## 5. Migrations

- `0001_baseline`: creates the current schema (PB collections via the PB API, raw tables via SQL). It is registered under the name `0001_baseline.go`; on a database that already ran the 79 old migrations, the baseline sees the existing collections and only records itself.
- The old migration names are recorded as applied on a fresh database (so a later binary never replays them) — PB marks applied by file name in `_migrations`.
- `0002_items`: the data migration. In one transaction at start: if any old message table exists, copy its rows into `items`/`receipts`/`events`, log a row-count report (`old table: rows → items/receipts`), drop the old tables. Idempotent: item ids are kept (old record ids are unique across tables — checked; a collision aborts), and a re-run finds no old tables.

## 6. Feature flags at the end (≤3)

Decided in phase 4; candidates kept: `MEGAMIND_ACCOUNT_LOGIN` (site login vs password, per hub), `MEGAMIND_OPS_V1` (ops endpoints exposed only where the broker ops are configured), `MEGAMIND_PROJECTS_V1` (GitHub projects). Message routing has no flag.

## 9. Generated inventory (file:line, non-test Go, `server/internal/megamind`)

### mm_requests
- directory_members.go: 549
- omni_await_inbox.go: 43 44 64 66
- omni_conversation.go: 393 554 573
- omni_delivery_rules.go: 153 157 187
- omni_direct_attachments.go: 121 124
- omni_event_log.go: 210 352 356
- omni_events.go: 230 232 260 307 310
- omni_gateway.go: 567 669 725 730 737 784
- omni_inbox_routing.go: 349 488
- omni_inbox_spawn.go: 53 245 312 319
- omni_labels.go: 140
- omni_operator.go: 402
- omni_person_inbox.go: 70 103 225 260 307 317 343 344 348 424
- omni_private_room.go: 96
- omni_projects_github.go: 101 425
- omni_session_history.go: 213 214 215
- omni_store.go: 828 874 905 926 951 1002 1028 1045 1050 1090 1138 1519 1534 1555 1703 1841 1864 1940 1998
- omni_user_requests.go: 264 374
- omni_v7_collab.go: 82 115 180
- omni_v7_composer.go: 143 150 167
- omni_v7_intake.go: 94
- omni_v7_send.go: 72 85 109
- omni_v8_tools.go: 196 208 615 659 693 791 1288 1290
- omni_v8.go: 207
- person_chat.go: 129 136 140 150 242 410 451 458 463
### mm_messages
- omni_await_inbox.go: 42
- omni_claims.go: 447
- omni_conversation.go: 554
- omni_delivery_rules.go: 149 222 227 230 231
- omni_direct_attachments.go: 121 133
- omni_event_log.go: 352
- omni_events.go: 230 307
- omni_gateway.go: 567 577 668 808 809
- omni_inbox_routing.go: 289 488
- omni_labels.go: 144
- omni_operator.go: 402
- omni_person_inbox.go: 66 70 103 149 223 259 303 341 423
- omni_session_history.go: 225 226 263
- omni_store.go: 723 737 794 798 858 926 1496 1701 1839 1940 1994
- omni_v7_parts.go: 66
- omni_v7_send.go: 72 85 426 517
- omni_v8_tools.go: 244 704 779 1278 1280
- omni_v8.go: 207
### mm_chat_messages
- omni_await_inbox.go: 70 82
- omni_chat_attachments.go: 195 216 359
- omni_chat.go: 432 451 508 535 557 833 837 847 917 934 941 1020 1044 1197 1198 1313 1317 1318 1322 1325 1341 1342 1352 1367 1369
- omni_event_log.go: 360 440
- omni_events.go: 280
- omni_inbox_spawn.go: 280
- omni_person_inbox.go: 63 69 103 107 123 171 261 305 425
- omni_private_room_repair.go: 48 53 57 58 59 62 71 103 106
- omni_private_room.go: 58
- omni_session_history.go: 216
- omni_store.go: 899
- omni_v7_collab.go: 78 173
- omni_v7_composer.go: 110 135
- omni_v7_intake.go: 51
- omni_v7_parts.go: 64 89
- omni_v7_send.go: 72 85 107 347 416 517
- omni_v8_tools.go: 1270 1272
- omni_v8.go: 207
- person_chat.go: 125 128 139 150 238
- person_spaces.go: 217
### mm_chat_wakes
- omni_await_inbox.go: 70 71 73 82 92 93
- omni_chat_attachments.go: 225
- omni_chat.go: 21 585 599 670 733 739 810 917 925 928 930 933 934 935 936 991 995 1342 1351 1369
- omni_events.go: 300 301
- omni_inbox_routing.go: 394 405 488 490
- omni_inbox_spawn.go: 257 313
- omni_person_inbox.go: 261 305 342 425
- omni_private_room_repair.go: 96
- omni_store.go: 1705 1845 1940 1990
- omni_v7_intake.go: 47
- omni_v7_send.go: 108
### mm_approvals
- omni_await_inbox.go: 67
- omni_events.go: 325 326
- omni_gateway.go: 711 767 769 774
- omni_store.go: 1204 1207 1238 1584 1843 1940 2017
### mm_handoffs
- omni_gateway.go: 567 815
- omni_session_history.go: 212
- omni_store.go: 2054 2059
- omni_v8_tools.go: 1298 1300
### mm_board
- omni_board.go: 25 59
- omni_v8_tools.go: 1308 1310
- omni_v8.go: 207
### mm_claims
- omni_claims.go: 179 328 474
- omni_v8.go: 207
### mm_device_commands
- directory_inbox_open.go: 103 142
- directory_members.go: 547
- omni_inbox_spawn.go: 176 184
- omni_operator_commands.go: 16 709 739
- omni_projects_github.go: 70 424
### omniCommands
- directory_inbox_open.go: 150 172
- omni_await_inbox.go: 68
- omni_events.go: 221
- omni_inbox_spawn.go: 203
- omni_operator_commands.go: 16 95 165 203 259 368 431 453 550 642 683 718 723
- omni_operator.go: 430
- omni_v8_tools.go: 697
- omni_v8.go: 207
### mm_person_inbox
- omni_person_inbox.go: 18 28 34 134 263 278 290 340
### mm_inbox_intake
- omni_inbox_routing.go: 409 413
- omni_person_inbox.go: 139
- omni_store.go: 1793
- omni_v7_intake.go: 140 143 144 145 150 168 205 211
- omni_v7_send.go: 113 277
### mm_inbox_notified
- omni_inbox_routing.go: 384 432 445 456 464 466 493
- omni_store.go: 1670 1679
### mm_person_ttl
- omni_person_inbox.go: 19 314 323 348
- omni_store.go: 1103
- person_chat.go: 492
### mm_v7_cutover
- omni_v7_features.go: 33 37 44
### mm_v7_send_replays
- omni_v7_send.go: 339 535
### mm_v7_composed
- omni_v7_composer.go: 101 171
### mm_follows
- omni_v7_collab.go: 97 149
### mm_event_log
- omni_event_log.go: 90 182 332 335 473 519 529
### mm_priority_events
- omni_events.go: 210
- omni_priority_store.go: 111
- omni_v8_tools.go: 359
### mm_time_entries
- omni_time.go: 61 88
### event paths
- omni_board.go:183:  omniEventsBus.publish(devices, omniEvent{"board", project})
- omni_claims.go:440:   bus.publish(devices, omniEvent{"overlap", project})
- omni_event_log.go:344:  app.OnRecordAfterCreateSuccess("mm_agents").BindFunc(func(e *core.RecordEvent) error {
- omni_event_log.go:348:  app.OnRecordAfterUpdateSuccess("mm_agents").BindFunc(func(e *core.RecordEvent) error {
- omni_event_log.go:352:  app.OnRecordAfterCreateSuccess("mm_messages", "mm_requests").BindFunc(func(e *core.RecordEvent) error {
- omni_event_log.go:356:  app.OnRecordAfterUpdateSuccess("mm_requests").BindFunc(func(e *core.RecordEvent) error {
- omni_event_log.go:360:  app.OnRecordAfterCreateSuccess("mm_chat_messages").BindFunc(func(e *core.RecordEvent) error {
- omni_events.go:166: func (b *omniEvents) publishDigest(device string, event omniEvent) {
- omni_events.go:194:  app.OnRecordAfterUpdateSuccess("mm_devices").BindFunc(func(e *core.RecordEvent) error {
- omni_events.go:198:  app.OnRecordAfterDeleteSuccess("mm_devices").BindFunc(func(e *core.RecordEvent) error {
- omni_events.go:202:  app.OnRecordAfterUpdateSuccess("users").BindFunc(func(e *core.RecordEvent) error {
- omni_events.go:206:  app.OnRecordAfterDeleteSuccess("users").BindFunc(func(e *core.RecordEvent) error {
- omni_events.go:210:  app.OnRecordAfterCreateSuccess("mm_priority_events").BindFunc(func(e *core.RecordEvent) error {
- omni_events.go:218:   b.publish(ids, omniEvent{"priority", e.Record.Id})
- omni_events.go:221:  app.OnRecordAfterCreateSuccess(omniCommands).BindFunc(func(e *core.RecordEvent) error {
- omni_events.go:223:    b.publish([]string{e.Record.GetString("device")}, omniEvent{"control", e.Record.Id})
- omni_events.go:226:    b.publish([]string{e.Record.GetString("device")}, omniEvent{"command", e.Record.Id})
- omni_events.go:230:  app.OnRecordAfterCreateSuccess("mm_messages", "mm_requests").BindFunc(func(e *core.RecordEvent) error {
- omni_events.go:235:      b.publish(omniTargetDevices(e.App, e.Record.GetString("to_kind"), e.Record.GetString("to_value")), omniEvent{"task", e.Record.Id})
- omni_events.go:257:   b.publish(ids, omniEvent{kind, e.Record.Id})
- omni_events.go:260:  app.OnRecordAfterUpdateSuccess("mm_requests").BindFunc(func(e *core.RecordEvent) error {
- omni_events.go:262:    b.publish(omniTargetDevices(e.App, e.Record.GetString("to_kind"), e.Record.GetString("to_value")), omniEvent{"task", e.Record.Id})
- omni_events.go:267:     b.publish([]string{a.GetString("device")}, omniEvent{"request", e.Record.Id})
- omni_events.go:274:    b.publish(ids, omniEvent{"request_update", e.Record.Id})
- omni_events.go:280:  app.OnRecordAfterCreateSuccess("mm_chat_messages").BindFunc(func(e *core.RecordEvent) error {
- omni_events.go:281:   b.personPost(e.App, e.Record)
- omni_events.go:288:     b.publishDigest(e.Record.GetString("device"), omniEvent{"chat", e.Record.Id})
- omni_events.go:297:   b.publish(ids, omniEvent{"chat", e.Record.Id})
- omni_events.go:300:  app.OnRecordAfterCreateSuccess("mm_chat_wakes").BindFunc(publishChat)
- omni_events.go:301:  app.OnRecordAfterUpdateSuccess("mm_chat_wakes").BindFunc(func(e *core.RecordEvent) error {
- omni_events.go:307:  app.OnRecordAfterUpdateSuccess("mm_messages", "mm_requests").BindFunc(func(e *core.RecordEvent) error {
- omni_events.go:314:    b.publish(omniTargetDevices(e.App, address, value), omniEvent{kind, e.Record.Id})
- omni_events.go:321:    b.publish([]string{e.Record.GetString("device")}, omniEvent{"approval_decision", e.Record.Id})
- omni_events.go:325:  app.OnRecordAfterCreateSuccess("mm_approvals").BindFunc(approvalDecision)
- omni_events.go:326:  app.OnRecordAfterUpdateSuccess("mm_approvals").BindFunc(approvalDecision)
- omni_events.go:329: // publishPerson hints the person streams (Desktop) of the given owners.
- omni_events.go:330: func (b *omniEvents) publishPerson(owners []string, event omniEvent) {
- omni_events.go:346: func (b *omniEvents) personPost(app core.App, message *core.Record) {
- omni_gateway.go:567:  se.App.OnRecordEnrich("mm_requests", "mm_handoffs", "mm_messages").BindFunc(func(e *core.RecordEnrichEvent) error {
- omni_inbox_spawn.go:312:  app.OnRecordAfterCreateSuccess("mm_requests").BindFunc(ensure)
- omni_inbox_spawn.go:313:  app.OnRecordAfterCreateSuccess("mm_chat_wakes").BindFunc(func(e *core.RecordEvent) error {
- omni_inbox_spawn.go:319:  app.OnRecordAfterUpdateSuccess("mm_requests").BindFunc(func(e *core.RecordEvent) error {
- omni_projects_github.go:70:  app.OnRecordCreate("mm_device_commands").BindFunc(func(e *core.RecordEvent) error {
- omni_v8.go:192: func omniWakeAll() {
- omni_v8.go:206:  wake 
- omni_v8.go:208:   app.OnRecordAfterCreateSuccess(c).BindFunc(wake)
- omni_v8.go:209:   app.OnRecordAfterUpdateSuccess(c).BindFunc(wake)
- omni_v8.go:213:  app.OnRecordAfterCreateSuccess("mm_agents").BindFunc(wake)
- omni_v8.go:214:  app.OnRecordAfterUpdateSuccess("mm_agents").BindFunc(func(e *core.RecordEvent) error {
- omni_v8.go:216:    omniWakeAll()
- space_sessions.go:371:  omniEventsBus.publishPerson(members, omniEvent{"space_work_updated", space.Id})

## 10. As built (deviations from §2–§6)

- `items.kind` is `message, ask, note, claim, handoff, command`; there is no `task` kind: a delegated task and an ask were one table and one behaviour (`delegate_task` stores an ask with a title), and the v7 board tasks had no writer. `held` is not a state: nothing in the hub holds an item (the 30 s hold is mm's outbox).
- `items.project` exists next to `place`: a post in a channel also carries its author's project, which routes its mentions. `from_device` exists for steer and device checks. `attachments_meta` keeps the original file names, sizes and types. `data` (JSON) holds the per-kind extras that are never filtered in SQL (display snapshots, answer provenance, steer mode, claim area, note kind).
- `client_id` is `<session>:<request_id>` for addressed items (the old idempotency was per session) and the raw request id for posts (per person), so `UNIQUE(from_person, client_id)` keeps both old guarantees.
- An answer to an ask is an item (kind `message`, `reply_to` the ask, `data.update` the state) addressed to the asking session; the newest one supersedes an unread older one. It is routed by the one routing function (G3 needs no special case). An answer to an mcp presence or the App stays put.
- `receipts.generation` fences a lease: a read leases an item to one session for a minute; the cursor commits only that generation, within the lease.
- `mm_device_commands` (operator and inbox_open commands) is **not** converted yet: it is the device control queue with its own lifecycle (available_at, transcript retention). Its creation hints go through `events`. Converting it is the next step.
- Flags: every routing flag is gone (`INBOX_ELIGIBLE_ONLY`, `COLLAB_V7`, `HIDDEN_SESSIONS`, `HUMAN_COMPOSER`, `DESKTOP_HUMAN_INGRESS`, `INBOX_HOME`); the product flags (account login, member gate, device prefs, inbox open v2, projects, ops, space sessions, link review, email code login, strict config, directory cutover) stay: they are outside the message model.
- The PB collection REST API and realtime no longer serve message rows (`items` has no list/view rules): no client used them (the web dashboard went with #43).
- The task of `start_session` is an ask too (`session_results.go`): `client_id` is `open:<command id>`, which also marks it. It is addressed to the computer until its session says hello, then to the session, with a receipt that is read from the start. `data.ended_by` says how it ended; `in_progress → in_progress` (a turn that ended) and `failed → done` (a session that was gone reports) are its own transitions, in `sessionTaskUpdate`, not in the state machine of the others.
