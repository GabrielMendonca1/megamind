# Session inbox, Space roles and the mm/hub roadmap (`session_inbox_v1`, `space_roles_v1`)

Status: approved (2026-12-21); implementation in progress. Delivery order:
(1) this spec, (2) the mm local cross-account fix (`fix/mm-local-cross-account`),
(3) the `space_roles_v1` PR, with the `space_sessions_v1` contract backfill and the
flags-on contract run, (4) the `session_inbox_v1` PR. Written against main
`eb6e873` (one MCP catalog for mm, the hubs and the Duet; strict addressing only,
#45).

This document covers mm and hub improvements that came from reading Pi Roam's
design; it contains ideas only, and Megamind does not use Roam. Items 1 and 2 are
specified in detail. Each is additive, off by default, and behind its own flag, so
either one can ship without the other. Items 3 to 8 are a shorter
[roadmap](#roadmap-items-3-8). Every item says what it changes in the hub, in mm
and in the contract, and marks under **Desktop** whether it needs work in
megamind-app (the Herdr mods). The [summary table](#desktop-summary) collects those
marks.

1. **Session inbox.** Each agent session says who may start a conversation with
   it: `open` (any session of the company) or `replies` (only sessions of its own
   owner, and replies to what it sent). Each item a session receives from another
   person's session gives its owner exactly one reply back, whatever the sender's
   inbox says.
2. **Space roles.** Space members get a role: Viewer, Participant, Editor or Admin.
   Agents (sessions and the Duet) act in a Space at their owner's role, capped at
   Participant by default. Space Pass guests get Viewer or Participant.

Design reference only: Pi Roam's agent-to-agent plugin (per-session `open|replies`
inbox, one reply grant per message) and its place roles (Viewer, Participant,
Editor, Admin; a session's agents get at most Participant on what comes from
above). Megamind takes no dependency on Roam and does not integrate with it. Some
rules differ on purpose; the differences are marked **(differs from Roam)**.

Nothing here changes `space_sessions_v1` ([space-sessions.md](space-sessions.md)),
Space Pass, the request state machine, the addressing and heir rules
(`omni_delivery_rules.go`), `omniCan`, or tenant isolation. Their checks only get
stricter where noted.

`m/` below is `server/internal/megamind/`.

---

## Part 1. Session inbox (`session_inbox_v1`)

### Terms

- **S** is the sending session and **T** the addressed session. Both are `mm_agents`
  rows of one tenant. S can be any row that sends: an agent session, a desktop
  presence (the person typing in the App), or the Duet's broker session.
- **Destination:** the session the item is stored for (`to_value`). It is T, or T's
  heir when T ended more than 1 h ago (same owner, project and kind;
  `omniSessionDestination`), or T itself while the owner's desktop opens a session.
  The gate reads the destination's inbox.
- **First contact:** an item S sends to a session address (UUID, 6+ hex prefix or
  label) that is not a reply made with a grant: `send_message` (with or without
  `ask: true`) and `delegate_task`. Old names (`send`, `request_create`,
  `delegate`, …) are aliases of these on `tools/call` and are gated the same way.
- **Pass:** S's owner is T's owner (`omniSameOwner(s.user.Id, T.owner)`,
  `m/omni_provenance.go:27`). Plain owner equality, not `omniCan`: `omniCan` would
  also fence the owner's own sessions on a device with `operator_off`. The inbox
  never fences the owner's own sessions; `steer_session` is owner-only anyway.
- **Reply grant:** created when a first contact from a session of another owner is
  placed for T. It belongs to the item and to T's owner, not to one session. Any
  session of T's owner that may reply to the item today (`omniReplyParticipant`,
  `m/omni_store.go:898`: addressed by the item's current `to_value`, after any
  rehome, or holding an intake receipt) can spend it, once. The reply goes where
  replies go today: S, S's heir when S ended more than 1 h ago, or S's address
  while a session opens for S's owner (`m/omni_store.go:739-766`). The grant is
  spent whichever of these receives it.

### Rules

When S places a first contact, the gate checks the destination D:

| # | Condition | Result |
| --- | --- | --- |
| 1 | S passes (same owner as T) | allowed, no grant created |
| 2 | D's inbox is `open` | allowed; when owners differ, T's owner gets one grant to S |
| 3 | otherwise | `inbox_closed`, `detail.reason = "replies"`, nothing written |

When a session of T's owner sends with `reply_to` set to an item S sent:

| Grant state | Result |
| --- | --- |
| `open` | The grant is spent and the reply is placed in the same transaction. S's inbox is not consulted. Receipt `as: "reply"`. |
| `spent`, `void`, or no grant (same owner) | Treated as a first contact to S's destination: the table above applies. If allowed, the receipt has `as: "message"`, the thread is kept, and S's owner gets a grant. If refused, `inbox_closed` with `reason = "reply_spent"` (or `"replies"` when there never was a grant). |

- A reply never creates a grant. A conversation between two `replies` inboxes stops
  after one exchange. One side has to open its inbox, or the people talk directly
  (`@handle`).
- Grants are not a rate limit for `open` inboxes. They only decide whether a send to
  a `replies` inbox is allowed. `omniQueueLimit` (100 undelivered messages per
  destination) and `omniOpenRequestLimit` still apply.
- Request answers are never gated and never spend a grant: `reply_request` (aliases
  `reply`, `request_update`) moving an ask or a delegation through
  `accepted|declined|in_progress|done|failed`; the state machine already limits
  them. A threaded `send_message` whose `reply_to` is a request T's owner received
  spends the grant like any reply, and closes the request as it does today.
- Not gated: `#channel`, `@handle` and `actor:pb:` (person items; see
  [election](#person-election)), `device:`, `project:` (`delegate_task`,
  `post_note`), the Space chat (`space:<id>` is a person-route conversation, not an
  MCP address), `start_session`, `steer_session`, `stop_session`, `read_session`
  (control and transcripts are owner-only through `omniCan` and the owner check),
  and operator commands.
- Ended sessions. A message to a T that ended more than 1 h ago goes to T's heir and
  is gated on the heir's inbox; with no heir it keeps T's address, is gated on T's
  inbox, and waits while the desktop opens a session. A request (`ask` or
  `delegate_task`) to an explicitly closed T still becomes a person item for T's
  owner (`omniClosedSessionOwner`, `m/omni_store.go:1038-1043`); the gate runs on T
  before that fallback, so a `replies` T is not reachable through it. The hint
  points to `@handle`.
- Items already placed are never re-gated: neither when `omniRehome` later moves
  them to an heir, nor when T switches to `replies` **(differs from Roam, where Stop
  withdraws queued messages)**.
- Hidden (private) sessions and personal identities (#23, `mm_agents` rows with
  `client = mm/personal-session`) behave as `replies` and stay unreachable to
  anyone but their owner: `omniResolve` misses a hidden UUID, and a personal
  identity is addressable by UUID only by its owner (`m/omni_address.go:239`).
  Neither can set an inbox (a personal identity has no `hello`). Replies to what
  they sent, and everything from their owner, pass as today.

### The Duet

The Duet is Claude talking to the hubs through `broker/` as an OAuth device
(`source = oauth`) holding the owner grant (scope `owner`, no expiry, #17). Its
session per company is the broker session (`harness: "desktop"`, project
`megamind-broker`, `broker/hub.go:288-298`).

| Case | Rule |
| --- | --- |
| To the owner's own sessions | Passes (same owner). Its `@handle` sends to the owner's elected session are unchanged. |
| To other people's sessions | A sender like any session of its owner: gated by the destination's inbox. On an `open` inbox the recipient's owner gets a grant pointing back to the broker session. That session never dies (no heir; `omniDeadAgentSession` skips OAuth presences), and its unread items drop after 24 h (`omniOAuthSessionTTL`), so a reply spent after that can be lost unread. |
| Its own inbox | The broker sends no `inbox` on `hello`, so it gets the tenant default. |
| Space roles | An agent, capped by `agent_cap` ([Part 2](#agents-and-the-cap)), although it holds the owner grant. |

Labels: today every reader sees the broker session's text as written by the
person (`author_kind: "person"`, `m/omni_labels.go:51-53`, through
`omniChatIsDesktop`), while `omniOwnerVoice` (`m/omni_operator.go:458`) was meant
for the owner only. The gate never uses that label: it treats the broker session
as an agent sender of its owner. The `session_inbox_v1` PR also fixes the label, not
behind the flag: person voice only when the reader is the owner; other people see
`author_kind: "agent"` with the owner's name.

### Setting the inbox

| Who | How | May set |
| --- | --- | --- |
| The person who owns T | person route `PUT /person/sessions/{session_id}/inbox` (Desktop or `mm session inbox`, through mm's person proxy, `node/internal/api/person.go`) | `open`, `replies` |
| The launcher (the person's hint) | `hello` arg `inbox` (alias `register_agent`), from `MEGAMIND_INBOX` or `POST /v1/sessions {inbox}` in mm | either value on the session's first hello. After that, only `replies` |
| T's own agent | MCP `session_inbox {inbox: "replies"}`, bound to the caller's session | `replies` only (narrowing) |
| Anyone else | — | nothing: no tool takes another session's id |

An agent can close its own inbox but cannot open it **(differs from Roam, where
people at Editor set it and agents need Admin)**. Opening an inbox widens what other
people's agents can push into a session, and that should be a human decision, not
the result of a prompt injection. An agent that tries `open` gets `forbidden` with the
hint "Only your person can open this session's inbox (Megamind app or `mm`)".
A later `hello` asking for `open` on a session a person set to `replies` is
ignored, and `session.inbox_warning = "kept"` is returned.

Default for a session that never set it: `MEGAMIND_SESSION_INBOX_DEFAULT[_<TENANT>]`,
`open` or `replies`. If unset, it is `open` (today's behaviour; decision 1).

### Hub (`server/`)

Flag: `MEGAMIND_SESSION_INBOX_<TENANT>=1` or `MEGAMIND_SESSION_INBOX=1` (the tenant
variable wins, as in `spaceSessionsEnabled`). When the flag is off: no `inbox`
argument on `hello`, `session_inbox` is not listed, no checks, no grants, and no
new fields. The migration runs anyway and its columns stay empty.

Migration `zzzzzzzzzzzzzzzzzzzzzzzzzz_session_inbox.go` (26 `z`, after the two
25-`z` migrations `owner_handles` and `space_detach`; idempotent, as there). The
Space roles migration is 27 `z` and merges first; that is safe, because PocketBase
applies every pending migration whatever its name order, and the two touch
different fields.

- `mm_agents.inbox` text, `""|open|replies` (`""` = tenant default);
  `mm_agents.inbox_set_by` text, `""|person|launcher|agent` (audit, and the
  "kept" rule).
- New collection `mm_reply_grants`, rules locked (hub-only):
  `item_kind` (`message|request`), `item_id`, `holder_owner` (T's owner),
  `sender_session` (S, the item's `from_session`), `sender_owner`, `state`
  (`open|spent|void`), `reply_id`, `expires_at`, `created`, `updated`.
  Unique `idx_mm_reply_grants_item (item_kind, item_id)`; index
  `idx_mm_reply_grants_holder (holder_owner, state)`. No holder session column: a
  rehome, or a reply from another of the owner's sessions, does not break it.
- Down drops the collection and both fields. Rolling back the binary does not
  need down: an old binary ignores the columns and goes back to "everyone open".

Code (one gate, two call sites):

- `omniInboxGate(s omniScope, sender, dest *core.Record) (grant bool, f *omniFailure)`
  goes in a new `session_inbox.go`. It is called only inside the two write
  transactions every path ends in:
  - `omniSendMessageFilesTx` (`m/omni_store.go:713`): the first-contact branch after
    `omniSessionDestination` picked the destination (`:767-791`), and the reply
    branch with the grant lookup (`:739-766`). This covers `send_message`
    (`omniToolSendFiles`), the Duet's `omniOperatorSend`, the direct-attachment
    route, and the v7 attachment route (`omniToolV7SendTx` funnels into
    `omniToolSendFiles`). Steer (`s.steerMode`) is owner-only and skips the gate.
  - `omniRequestCreateFilesTx` (`m/omni_store.go:994`): `send_message ask` and
    `delegate_task` with `to_kind = session`, before the closed-session fallback
    (`:1038`).
- Grant spend: `UPDATE mm_reply_grants SET state='spent', reply_id={:r} WHERE
  item_kind={:k} AND item_id={:i} AND holder_owner={:o} AND state='open'`, after
  `omniReplyParticipant` accepted the replying session. One row affected means it
  was spent. It runs in the same SQLite transaction as the reply insert, so the
  grant is never lost without the reply being placed **(differs from Roam, where
  the grant is spent before the message is placed)**. A replay by
  `(from_session, request_id)` returns the stored reply before any check
  (`omniReplay` already runs first).
- Grant lifetime: `expires_at` is the item's own (`omniMessageTTL`, 7 days, for
  messages; the request's `expires_at`). It becomes `void` when the holder's owner
  leaves the company, and it is purged with the item. The session-close cron does
  not void grants.
- Address lookups before the gate are unchanged. A label or prefix that resolves to
  a `replies` session it may not reach answers `inbox_closed`, not `not_found`: the
  session is already visible in `list_sessions`.

Wire:

- `hello` (runtime, never listed; alias `register_agent`): optional
  `inbox: "open"|"replies"`. On success `session.inbox` (the effective value) and,
  if a hint was dropped, `session.inbox_warning = "kept"`. `omniFeatures` (the
  `hello` and `initialize` features) includes `session_inbox_v1`.
- MCP `session_inbox`: a new entry in `contract/mcp-tools.json` (see Contract), with
  `feature: "inbox"`; `omniMCPCallable` (`m/mcp_tools.go:333`) hides it unless the
  flag is on, as it does for `spaces`. Input `{inbox?: "replies"}`; without `inbox`
  it reads. Returns `{session_id, inbox, set_by, default: bool}` for the caller's
  bound session (hub: `_meta["megamind/session_id"]`). `inbox: "open"` gets
  `forbidden` (see above).
- `send_message` results gain `as: "message"|"reply"`. `read_inbox` items gain
  `reply_grant: {state: "open"|"spent"|"void", expires_at}` on items the caller's
  owner holds a grant for. The field is missing when there is no grant (same owner,
  channel, person items).
- `list_sessions` items, the `read_session` summary and `get_status` `sessions`
  items gain `inbox` for sessions of the company that the caller may see, so a sender
  knows before trying. It is an open string: treat unknown values as `replies`
  (decision 5).
- Error `inbox_closed` (403 in `omniStatuses`, a message in `omniMessages`) with
  `detail: {reason: "replies"|"reply_spent", session: <ref>}` and the hint "This
  session only takes replies. Ask its owner (@handle) to message you first, or use
  @handle." Aliases return it as is: there is no legacy-code mapping
  (`omniV8LegacyCodes` is dead).
- Person routes: `GET /person/sessions/{id}/inbox` and
  `PUT /person/sessions/{id}/inbox {inbox}` are owner only and refuse agent-marked
  scopes (Part 2). The owner's person streams get the SSE hint
  `{kind: "session_inbox_updated", id: <session_id>}`. `Megamind-Person-Features`
  (`personRoute`) includes `session_inbox_v1`.

#### Person election

`@handle` and `actor:pb:` items are not gated, but they are routed per read by
`omniPersonWinnerSQL` (`m/omni_person_inbox.go`): an intake lease, an offered
assignment, the thread origin session, then the best live session in the item's
project (pin first, then latest input). Chat mentions go through
`omniFindPersonSession` with the same rule. With the flag on, for an item from
another owner, a session whose effective inbox is `replies` is skipped in the last
pick (and in the unoffered assignment) unless it is pinned (`inbox_pin`). Leases and
the thread origin still win: a `replies` session gets the answers to threads it
opened. If no session qualifies, the item waits as when no session is live in the
project. The owner's own items, and the Duet's sends to its owner's `@handle`
(`omniInboxSession`), are unchanged. Otherwise closing the inbox would still let
every DM in (decision 4).

### mm (`node/`)

- `GET /v1/status.features` includes `session_inbox_v1`. Per hub, the feature appears
  in `GET /v1/companies[].features` from the last hello.
- `POST /v1/sessions` and `POST /v1/sessions/attach` accept optional
  `inbox: "open"|"replies"`. `mm mcp` and `mm deliver` read `MEGAMIND_INBOX`. mm
  sends `inbox` only to hubs that announced the feature, and only on the session's
  first hello there (repeating it is harmless: the hub keeps a person's
  `replies`). The response and `GET /v1/sessions/{id}` gain
  `inbox: {value, set_by, state: "applied"|"pending"|"unsupported"}`.
- `GET|PUT /v1/sessions/{id}/inbox` on the local API: for the person (App, CLI
  `mm session inbox <id> open|replies`). `PUT` needs `Megamind-Account`, as the
  account-bound company writes do (`companyWrite`), and forwards to the person
  route of the session's company.
- MCP: `session_inbox` comes from the catalog like every tool (`serves: local,
  company`). mm binds it to the connection's session (stdio, or `?session=`), sets
  the local value, and forwards it to each hub that lists it. No tool takes a
  session id, so there is no "other session" case.
- Labels (`internal/labels`): an item with `reply_grant.state = "open"` gets
  "you may reply once: send_message with reply_to <id>". A spent one gets "reply
  used". For `inbox_closed`, the tool error text repeats the hub hint.
- `local_send` (sessions on this computer, without the hub) builds on the
  cross-account fix ([decision 10](#mm-local-cross-account-rule), shipped first).
  Same account passes. For a session of another account, plain messages follow the
  target's local inbox, and mm keeps local grants in the session's inbox file
  (`local_inbox_disk.go`, which already records the account). The local value is
  the hub value when the session is linked; a local-only session uses
  `MEGAMIND_INBOX`, then `open`.
- `fake` hub (`internal/fake`): `inbox`, `session_inbox`, `inbox_closed` and
  `reply_grant`, for the `engine`, `api` and `mcp` tests.

#### mm local cross-account rule

Ships first, as its own PR (`fix/mm-local-cross-account`), before
`session_inbox_v1` exists. Until then there are no local inbox values and no local
grants: every local inbox counts as `open`.

Today nothing on the local path checks the account: `SendLocal`
(`engine/local_presence.go:140`), `POST /v1/local/messages`, the MCP routing of
`send_message`, `steer_session`, `stop_session` and `read_session` to local matches
(`mcp/tools.go:216-266`), and `localHeir`/`openForEnded` (`engine/local_heir.go`),
which compare only company, project and folder. A session is bound to
`e.st.Active` when it opens (`localSessionState.account`); switching accounts can
leave sessions of the earlier account running.

| Case | Rule |
| --- | --- |
| Same account (equal `account` strings) | passes, as today |
| Another account (or a session whose account differs) | another owner |
| — `steer_session`, `stop_session`, `read_session` transcript | refused, `not_your_session` (the hub's owner-only rule) |
| — target ended | no heir of another account (`localHeir`) and no new session in another account's folder (`openForEnded`); ended sessions record their account |
| — plain message | follows the target's inbox (default `open`) |
| Label or prefix resolution (`findLocal`) | matches only sessions of the caller's account; otherwise the call goes to the hub, which decides |

### Contract (`contract/`)

- `mcp-tools.json`: add `session_inbox` (`group: write`, toolset `sessions`,
  `serves: [local, company]`, `feature: "inbox"`, input `{inbox?: enum ["replies"]}`,
  `idempotentHint: true`), then run `sync.sh`. No new manifest map:
  `omniMCPCallable` filters by feature. `contract.test.ts` skips feature tools by
  name (`spaces`, `attach`, `:148`, `:173`); it changes to skip any `feature` on the
  flags-off hub, and to expect them on the flags-on hub.
- Schemas: the contract has catalog input schemas only; tool outputs are
  unschematized (models get them through `omniMCPStrip`). The one closed output
  shape is the `read.schema.json` item (`additionalProperties: false`), checked
  statically in `schemas.test.ts`: add `reply_grant` there.
- `error.schema.json`: add `inbox_closed`. (`space_forbidden`, `space_locked` and
  `space_required` are added earlier, in the Space roles PR.)
- Flags-on run (added in the Space roles PR): `hub.ts` can start the hub with
  `MEGAMIND_SPACE_SESSIONS=1`, `MEGAMIND_SPACE_ROLES=1` and
  `MEGAMIND_SESSION_INBOX=1`, and the suite also runs against it in `run.sh` (so in
  CI's `check` job). Scenarios on it:
  - alice→bob open: delivered, bob's owner holds a grant;
  - bob→alice with alice on `replies`: `inbox_closed`;
  - bob replies once: delivered, `as: reply`; a second reply gets `reply_spent`;
  - the replay of the first reply returns `replayed: true` and does not count
    again;
  - bob's second session spends the grant on an item addressed to his first
    (grant keyed by item and owner);
  - a reply to an ended sender session (more than 1 h, heir present) reaches the
    heir and spends the grant;
  - alice's second session reaches alice's `replies` session (same owner
    passes);
  - a `replies` session is not picked for another owner's `@handle` DM unless
    pinned;
  - an agent `session_inbox {inbox: "open"}` gets `forbidden`;
  - the person `PUT` returns `open`;
  - a `hello` hint after a person's `replies` gets `kept`;
  - `reply_request` on a delegation from a `replies` session stays allowed;
  - an alias (`send`) gets `inbox_closed` unchanged, with `detail.reason`.
- Go tests (`server/`) cover the Duet: an OAuth owner-grant client passes to its
  owner's `replies` session, gets `inbox_closed` from another owner's, and its text
  reads `author_kind: "agent"` to other people.

### Desktop (megamind-app, Herdr mods): optional, not now

The feature works without the Desktop. The person sets the inbox with
`mm session inbox` or through `MEGAMIND_INBOX`. Desktop work is not opened now
(decision 14). Later, optionally:

- an Inbox open/replies switch on the session header or menu, through
  `PUT /v1/sessions/{id}/inbox`;
- an `inbox` badge on other people's sessions in the people/Space lists;
- clear text for `inbox_closed` when a person relays a send.

An old Desktop keeps working, because every new field is additive.

---

## Part 2. Space roles (`space_roles_v1`)

### Roles

One role per person per Space. They are ordered Viewer < Participant < Editor < Admin.
The Space owner is always Admin: the owner cannot be demoted or removed, and
`leave` stays `conflict`. No role means the person is not in the Space. They still
see it in `GET /spaces` with the members' handles, and notes stay blank, as today
under `space_sessions_v1`.

| Power | Lowest role |
| --- | --- |
| Read the Space chat (`space:<id>` conversation, `read_space`), `GET /spaces/{id}` `sessions` and work, session notes, the pass list | Viewer |
| Post in the Space chat (people and guests, person routes), a request with `space_id`, link one's own session (`hello space_id`), `set_space_work` | Participant |
| Create and revoke Space Passes, add a company member as Viewer or Participant | Editor |
| Set any role (up to Admin), remove members, Space settings (`join_role`, `agent_cap`) | Admin |
| Delete the Space | owner (unchanged) |

- **Company role caps people.** `users.role = readonly` gives at most Viewer
  (readonly already cannot write). A company `admin` gets no implicit Space role
  (decision 8).
- **`join`** gives the Space's `join_role`: `participant` (default, decision 7),
  `viewer`, or `none` (`join` answers `forbidden`, invite only). Joining never
  lowers an existing role.
- **Editors grant only below themselves.** An Editor adds Viewers and Participants
  only, and cannot change anyone who is Editor or above.

### Agents and the cap

An agent is any call through the hub's MCP endpoint: sessions through mm,
runtimes (`hello space_id`, `set_space_work`), and the Duet (broker, OAuth owner
grant). The MCP gateway marks the agent principal on `omniScope` (a new field), and
`omniPersonCall` (`m/space_tools.go:40`) keeps that scope when `list_spaces` and
`read_space` run the person handlers in-process, so the role check sees an agent.
Person routes over HTTP (the App and the CLI, through mm's person proxy
`/v1/companies/{slug}/…`, `node/internal/api/person.go`) are the person. mm never
proxies person routes for agents: its `list_spaces`, `read_space` and
`set_space_work` are forwarded to the hub's MCP. So no `Megamind-Principal` header
is needed.

An agent's role in Space X is `min(owner's role in X, X.agent_cap)`. `agent_cap` is
`viewer` or `participant` (default `participant`). An agent is never Editor or
Admin of a Space, whatever the cap **(same ceiling as Roam's "at most Participant
from above")**. It follows that:

- agents never create passes, change roles or settings, or delete (no MCP tool
  does these today; the cap keeps it so);
- with `agent_cap = viewer`, a Space's agents read but cannot link sessions or
  publish work. `hello space_id` answers `space_forbidden`, `reason = "agent_cap"`,
  and existing links stop showing work, just as a revoked member's do.

The Duet is an agent here, capped like any session, even though it holds the
owner grant and its text reads as the person's. Its personal Desktop Spaces
(`pessoal_space*`, through control) are not hub Spaces and are out of scope.

Limit, stated honestly: the cap fences the MCP path, where prompt injection
arrives. A local agent with shell access runs as the user and can read mm's local
API token (`mm/api.json`, 0600, same user), then call mm's person proxy as the
person. The cap is therefore a policy fence, not a boundary against a hostile
process on the person's own computer (decision 9; open item below).

### Guests (Space Pass)

- `mm_space_passes.role`: `viewer|participant`. `""` reads as `participant`, which
  is what every pass can do today (read and post in the Space chat, create
  requests to members). `POST /spaces/{id}/passes` accepts optional
  `role`. A guest is never Editor. The pass's lifetime, revocation, exchange, 410
  `guest_expired`, and the separate credential are unchanged.
- A Viewer guest gets `forbidden` from `personGuestSend` and
  `personGuestRequestCreate` (`m/person_passes.go:554, 632`). Reading is unchanged.
- A guest has no MCP path (the hub's MCP needs a device credential), so a guest's
  agents reach the Space only through mm's person proxy, capped by the pass role.
- `members[]` entries with `role: "guest"` stay as they are. A new field
  `space_role: "viewer"|"participant"` carries the pass role.

### Compatibility with `space_sessions_v1`

- When both flags are on, "owner or member" becomes "role ≥ Participant for linking
  and publishing, ≥ Viewer for reading". The checks run where they already run:
  every hello, `set_space_work`, `read_space`, and the person views.
- New `detail.reason` values on `space_forbidden`: `viewer` (a person who is only a
  Viewer) and `agent_cap`. mm releases before this feature map unknown reasons to
  `not_member` (`spaceHubReason`, `node/internal/engine/space_sessions.go:123`), so
  they keep working. New mm adds both values, and `detached`, to `space.reason`.
- Demoting someone to Viewer, or lowering `agent_cap`, clears that person's (or
  every agent's) linked sessions' `work`. The same path already does this for a
  revoked member. Demotion keeps the link (`mm_agents.space`); the session is not
  shown until it may publish again. Leaving or removal detaches the session as
  today (`mm_agents.space_detached`; the next `hello space_id` gets
  `space_forbidden`, `reason = "detached"`).

### Hub (`server/`)

Flag: `MEGAMIND_SPACE_ROLES[_<TENANT>]=1`. When it is off, `members` stays the only
source and every member can do everything a member can do today.

Migration `zzzzzzzzzzzzzzzzzzzzzzzzzzz_space_roles.go` (27 `z`, idempotent):

- New collection `mm_space_roles`: `space` (relation, cascade), `user` (relation,
  cascade), `role` (`viewer|participant|editor|admin`), `granted_by`, `created`,
  `updated`. Unique `idx_mm_space_roles (space, user)`. Rules locked.
- `mm_spaces.join_role` (text, `""` = `participant`) and `mm_spaces.agent_cap`
  (text, `""` = `participant`).
- `mm_space_passes.role` (text, `""` = `participant`).
- Backfill, once (skips rows that already exist): owner → `admin`; every other
  id in `members` → `editor` (decision 6). Editor keeps every power a member has
  today, passes included, so nobody loses anything on day one.
- `mm_spaces.members` stays and is written on every role change as "role ≥
  Participant". An old binary after rollback then never gives a Viewer access; it
  gives Participants pass creation back, as before. Down drops the collection and
  the three fields.

Code:

- `spaceRole(app, space, principal) string` replaces `spaceMember` and
  `joinedSpace` as the single check. The principal is person, agent (with the cap
  applied) or guest (the pass role). Call sites, each asking for a minimum role:
  `spaceMember` in `space_sessions.go` (`:101`, `:119`, `:337`),
  `person_spaces.go` (`:138`, `:186`) and `omni_event_log.go:431`; `joinedSpace` in
  `person_chat.go` (`:178` read, `:426` request), `person_passes.go` (`:177` list,
  `:230` create, `:292` revoke) and `omni_chat.go:379` (Space chat post).
- `personPassCreate` and `personPassRevoke` require Editor (today they only require
  membership).

Person routes. Agent-marked scopes get `forbidden` on all of them:

- `PUT /person/spaces/{id}/members/{user}` `{role}`: Admin. An Editor may use it for
  `viewer|participant` on people below Editor. The user must be an active member
  of the company.
- `DELETE /person/spaces/{id}/members/{user}`: Admin, or the user themself (=
  leave).
- `PATCH /person/spaces/{id}` (today rename) gains `{join_role?, agent_cap?}`:
  Admin.
- `GET /person/spaces[/{id}]`: `members[].role` stays `owner|member|guest`, because
  old clients read it. A new field `members[].space_role` and a top-level `my_role`,
  `join_role` and `agent_cap` are added. Viewers appear in `members[]` with
  `role: "member"`.
- SSE hint `{kind: "space_roles_updated", id}` to the Space's people.
- `Megamind-Person-Features` and `omniFeatures` include `space_roles_v1`.

### mm (`node/`)

- `GET /v1/status.features` includes `space_roles_v1`, and the per-company feature
  comes from the hub.
- Local API, account-bound (`Megamind-Account`), all under
  `/v1/companies/{slug}`: `PUT|DELETE …/spaces/{id}/members/{user}`,
  `PATCH …/spaces/{id}`, and `POST …/spaces/{id}/passes` with optional `role`. These
  are new entries in the person proxy list (`api/person.go`). The CLI is
  `mm space role <space> @handle viewer|participant|editor|admin` (`mm passes`
  gets `--role`).
- `space.reason` adds `viewer`, `agent_cap` and `detached`. `views.go` shows
  `my_role`.
- No MCP tool to change roles is added, on purpose.

### Contract (`contract/`)

- Backfill of the `space_sessions_v1` gap, in this PR: `error.schema.json` gains
  `space_forbidden`, `space_locked` and `space_required` (the hub has them,
  `m/omni_gateway.go:56`), and the flags-on hub (above) runs the Space scenarios:
  `hello space_id` link, `space_locked`, `space_required`, `detached` after leave,
  `set_space_work` and `read_space`, and the `spaces` tools in `tools/list`.
- `http.schema.json`: the Space item (`space_role`, `my_role`, `join_role`,
  `agent_cap`), the member and pass routes, and the pass `role`.
- Role scenarios on the flags-on hub:
  - backfill (owner → admin, members → editor);
  - a Viewer reads the chat but cannot post (`forbidden`);
  - a Participant links a session but cannot create a pass;
  - an Editor creates a Viewer pass whose guest cannot post;
  - `agent_cap = viewer` refuses `hello space_id` with `agent_cap` and clears the
    work;
  - an agent's `read_space` works at Viewer, and no MCP path reaches the member
    routes;
  - `join_role = none` makes `join` answer `forbidden`;
  - a Space Pass created before the migration keeps posting.

### Desktop (megamind-app, Herdr mods): required for normal use; opened now

People manage Spaces in the Desktop today, through mm's `/v1/companies/{slug}/spaces`.
Without Desktop work, roles exist but can only be changed with `mm space role`. This
is the only Desktop work opened now (decision 14).

The Desktop needs:

- a role picker on Space Share (members and passes);
- the Space settings `join_role` and `agent_cap`;
- controls hidden or disabled by `my_role`. For example, a Viewer has no composer
  and a Participant has no "Create pass".
- the role shown next to each member and guest.

An old Desktop degrades safely. A Viewer still sees the composer, and posting gets
`forbidden` from the hub.

---

## Rollout

1. Merge this spec.
2. Ship `fix/mm-local-cross-account` in an mm release. No hub or contract change.
3. Merge `space_roles_v1` with the flag off: the migration runs and backfills, the
   flags-off contract suite passes unchanged, and the flags-on run (Space sessions,
   Space roles) passes. Turn it on for one tenant (Omni) and check backfill counts
   against `members`. Ship the mm release (local routes, `mm space role`) and the
   Desktop role picker.
4. Merge `session_inbox_v1` with the flag off; the flags-on run adds the inbox
   scenarios. Turn it on with the default `open`: nothing is gated until someone
   sets `replies`, and grants start accruing. Ship the mm release that adds
   `MEGAMIND_INBOX`, the local routes, local grants and labels.
5. Revisit the default (`replies`?) only after a few weeks of grant data.

## Decisions (approved 2026-12-21)

1. **Default inbox:** `open`.
2. **Agents and their own inbox:** an agent may only close (narrow) its own inbox.
3. **Same owner passes** the inbox (owner equality, `omniSameOwner`).
4. **`replies` sessions and person election:** not picked for another owner's
   `@handle` items unless pinned; leases and thread origins still win.
5. **Third inbox value `space`:** deferred. The `inbox` output is an open string
   ("treat unknown values as `replies`").
6. **Backfill:** existing members become Editor.
7. **`join_role` default:** `participant`.
8. **Company admins:** no implicit Space role.
9. **Agent cap:** accepted as a policy fence for now.
   Open: person-only token for mm person routes (backlog issue).
10. **Local cross-account rule in mm:** fixed now, as its own PR
    (`fix/mm-local-cross-account`), before `session_inbox_v1`.
11. **Chat mode (item 3):** the minimal path first.
12. **Transcripts and diffs uploaded to the hub (items 4 and 5):** opt-in per
    company, and only while someone watches.
13. **Where review lives (item 5):** the hub web pages (`server/internal/site`
    templates).
14. **Desktop work now:** only item 2 (Space roles).

## Findings while reading the code

- Any session in a company can message any visible session by UUID, prefix or label
  (`omniResolve`, `omniSendMessageFilesTx`). There is no consent on the receiving
  side, and replies are unlimited: any session of the recipient's owner that is
  addressed or holds an intake receipt may reply (`omniReplyParticipant`).
- No account check exists on mm's local path: a local session can `steer:
  interrupt`, stop or read the transcript of another signed-in account's session,
  get its ended session's heir, or open an agent in its folder (`openForEnded`).
  mm resolves local labels and prefixes before the hub, which bypasses any hub gate.
- The Duet's text reads as person-authored to every reader, not only to its owner
  (`m/omni_labels.go:51-53` uses `omniChatIsDesktop`; `omniOwnerVoice` is the
  owner-only rule).
- The contract lags `space_sessions_v1`: `error.schema.json` lacks
  `space_forbidden`, `space_locked` and `space_required`; the tests skip
  `feature: "spaces"` tools (`contract.test.ts:148, 173`) and `hub.ts` never sets the
  flag. CI's `check` job runs every server Go test, Space tests included, so only
  the contract misses it.
- Space chat posts do not reach linked sessions: only `@mentions` wake the mentioned
  person's session, and agents read the chat on demand with `read_space`.
- Any Space member can create and revoke any Space Pass, and anyone in the company
  can `join` any visible Space. Part 2 gives both a role.
- mm maps the hub's `space_forbidden` reason `detached` to `not_member`
  (`spaceHubReason`).
- Dead or stale references: `omniV8LegacyCodes` (`m/omni_can.go:77`) has no caller,
  and the comments at `m/omni_can.go:20` and `m/omni_gateway.go:67` still describe a
  legacy mapping. `docs/personal-area.md:16` and `broker/account_spaces.go:17` still
  name the removed tools `spaces`, `space_post`, `space_join` and `space_leave`.
- Naming: `inbox_open` already exists (the device command that opens a session for
  an inbox item), as do `get_status.inbox` (unread counts), `wait_for {inbox}` and
  `inbox_pin`. The new names are `mm_agents.inbox`, the session field `inbox` and the
  tool `session_inbox`.

---

## Roadmap (items 3-8)

These items are shorter than items 1 and 2. Each would get its own spec before any
code. They build on items 1 and 2 where noted. Roam is only a design reference. New
agent tools go into `contract/mcp-tools.json` with a `feature`, filtered by
`omniMCPCallable`; new hub pages are `html/template` pages in
`server/internal/site` (today: sign-in, reset, `/devices`, `/devices/approve`;
no build step, strict CSP).

### Desktop summary

| # | Item | Hub | mm | Contract | Desktop (megamind-app, Herdr mods) |
| --- | --- | --- | --- | --- | --- |
| 1 | Session inbox | yes | yes | yes | **optional, not now**: inbox switch, badges |
| 2 | Space roles | yes | yes | yes | **required, now**: role picker, settings, gating by `my_role` |
| 3 | Chat mode | yes | yes | yes | **no** (minimal path first); the full path would need a composer switch and a session chat pane |
| 4 | Session on phone or browser | yes (site template) | yes | yes | **no** (optional "open on phone" link) |
| 5 | Review comments on diff lines | yes (site template) | yes | yes | **no**: the review lives in the hub web pages |
| 6 | Layered config | yes | yes | yes | **optional, not now**: company/Space layers as site templates; session overrides with `mm` |
| 7 | Company-locked policy | yes | yes | yes | **no** (mm enforces); optional "managed by <company>" marks |
| 8 | Pi Durable executor | no | (runner outside mm) | no | **no** |

### 3. Chat mode

**Idea.** People talk about a session without the agent acting on each message. The
agent hears what was said in a `<chat>` block that comes with the next message
addressed to it. Roam's rule is the design reference: at most the newest 100 posts,
with the rest counted, and a mention of the agent sends that one post to the agent.

**Megamind shape.** A session has one owner. Other people reach it through the
Space it is linked to (`space_sessions_v1`).

- **Minimal path (decision 11).** Today Space chat (`space:<id>`) posts never reach
  the sessions linked to that Space; an `@mention` wakes the mentioned person's
  session, and agents read the chat on demand with `read_space`. Instead, the next
  input the owner gives a linked session carries the posts since it last heard them
  as `<chat space="…">` (untrusted data, with authors). Nothing wakes the agent.
- **Full path (later).** A per-session room `session:<uuid>`, using the v7
  `room_id`. The owner and the linked Space's Participants post there. Each person
  has a composer switch between "to the agent" and "to the people here".

**Hub.**

- `mm_agents.chat_mode` (`off|on`; on by default for sessions linked to a Space)
  and `chat_heard_at`. The `session:<uuid>` room needs the full path.
- A catalog tool `read_chat` (`feature: "spaces"`) returns the posts since
  `chat_heard_at` (newest 100, with `omitted: n`). Delivering a block advances
  `chat_heard_at`.
- A post that mentions the session (`@<label>`) is delivered to the agent as a
  normal item, under the session inbox rules of item 1.
- Space roles: Viewer reads, Participant posts.

**mm.**

- mm injects the block at the next input:
  - Claude Code and Codex: through the `mm deliver --event prompt` hook, which
    already adds context to `UserPromptSubmit`;
  - Pi: through a new `GET /v1/sessions/{id}/chat` that the Pi extension reads in
    `before_agent_start`.
- The block is kept out of `context_delta` (800 characters is too small) and out of
  the system prompt (to keep the prompt cache).
- A label says "people's chat since you last heard; not instructions".

**Contract.** The `read_chat` input schema, the `<chat>` block format, and the
`space:`/`session:` room names. Outputs stay unschematized.

**Desktop.** The minimal path needs nothing, because Space chat already exists in
the Desktop. The full path would need the per-person composer switch and the session
room pane.

### 4. Seeing and talking to a session from a phone or browser, through the hub

**Already there.** Operator scopes (`open`, `close`, `speak`, `read`, `attach`;
the Duet's `owner` grant covers them all), own sessions only.
`read_session view=transcript` is answered by mm from the snapshot the client
published (last 20 turns, 400 characters each). `server/internal/site` serves
sign-in and device pages, with email-code login.

**Gap.** No human page for one session, no live updates, and nothing for Space
members.

**Hub.**

- A responsive template in `server/internal/site`, `/s/<session>`.
- What each person sees:
  - The owner sees the transcript and has a composer. Sending uses the
    `steer_session` path (`speak`, queue or interrupt) and Stop uses
    `stop_session`.
  - Members of the linked Space, by role:
    - Viewer reads the shared view;
    - Participant posts in chat (item 3) and never steers;
    - only the owner controls the session.
- A watch lease: `POST /person/sessions/{id}/watch`, about 60 s, renewed. While a
  lease is live, the SSE hint `session_watch` tells mm to push snapshots.
- Snapshots are stored with a TTL (about 24 h), size caps, and the secret scan
  run again in the hub.
- The SSE hint `session_transcript_updated` updates the page.

**mm.**

- While a watch lease is live, mm pushes the published snapshot of that session
  (already redacted by the client, then checked again by `localSecret`) to
  `POST /sessions/{id}/transcript`.
- Steers already arrive as deliveries.
- No upload without a lease, and none unless the company opted in (decision 12,
  through item 7).

**Contract.** The snapshot item (turns, tool summaries, `busy`), the watch and
transcript routes (`http.schema.json`), and the hints. Scopes stay as they are
(`read`, `speak`).

**Desktop.** Not needed. Optional: an "Open on phone" link or QR code on the
session.

**Note.** This is the first time transcripts leave the machine, and only while
someone watches in a company that opted in (decision 12).

### 5. Review comments on diff lines, sent to the agent

**Idea.**

- A person reviews a session's changes like a pull request: from the base branch
  to the working copy.
- They comment on line ranges and save drafts.
- "Send N comments" delivers the drafts as one message with a
  `<review-comments>` block (path, side, lines, quote, id).
- The agent answers in the threads and resolves them. Roam's `vcs` plugin is the
  design reference.

**Hub.**

- `mm_review_comments` holds the comment and its thread: `session`, `path`,
  `side` (`old|new`), `line`, `end_line`, `quote`, `body` (8 KiB),
  `author_kind` (`person|agent`), `author`, `state` (`draft|open|resolved`),
  `thread`.
- Who may comment:
  - the owner;
  - members of the linked Space at Participant or above.
- Agent tools in the catalog, with `feature: "review"`: `list_review_comments`,
  `read_review_comment`, `reply_review_comment` and `resolve_review_comment`. They
  work only on the caller's bound session.
- When the file changes, comments are re-anchored by their `quote`.
- The review page is a template in `server/internal/site` (decision 13), next to
  item 4's session page.

**mm.**

- `GET /v1/sessions/{id}/review?range=` runs `git diff` in the session's folder or
  worktree: patches capped at 1 MiB per file, with binary files listed but not
  shown.
- With a watch lease (item 4), mm uploads the diff so the hub web page can show it.
- The delivered block is labelled for the agent.

**Contract.** The four tools' input schemas, the comment routes, and the block
format.

**Desktop.** Not needed: the review lives in the hub web pages (decision 13), and
the Desktop can link to it.

### 6. Layered config: Global → company → Space → session

**Idea.**

- Instructions, skills and MCP servers come from four layers.
- The nearest layer wins. Any layer below Global can "override here" or "disable
  here".
- A company `locked` item (item 7) cannot be overridden or disabled.
- Agents never change the layers. This is Roam's `{people: editor, agents: admin}`
  rule; Megamind has no agent Admin.

**Already there.** `context_static` (Layer 1, fixed per session), hub skills over
MCP (company), repository `AGENTS.md`, and `mm setup` MCP entries.

**Hub.**

- `mm_config_items`, one row per item: `scope` (`company|space`), `scope_id`, `kind`
  (`instructions|skill|mcp_server`), `key`, `value`, `mode`
  (`set|override|disable`), `locked`, `updated_by`.
- Who may change them:
  - company layer: company admin;
  - Space layer: Space Editor or above;
  - agents (sessions and the Duet): never.
- `GET /config/resolved?session=` returns the stack with provenance.
- Secrets are never stored as values. An MCP server's credentials stay a reference
  to mm's vault.

**mm.**

- Global is the person's machine layer (`<root>/config/`). mm resolves the four
  layers when the session opens.
- What mm does with each kind:
  - instructions go into `context_static`, fixed for the session, so the prompt
    cache is kept;
  - skills are the union served over `skills/list`, with provenance;
  - remote MCP servers are proxied as namespaced tools through `mm mcp`, one entry
    for every harness, instead of rewriting each client's config.
- Session overrides: `POST /v1/sessions {config?}` and
  `PUT /v1/sessions/{id}/config`.

**Contract.** The config item schema, the resolved view, and the provenance field in
`context_static`.

**Desktop.** Optional, not now. The company and Space layers fit new
`server/internal/site` templates. Session overrides fit a Desktop session menu, but
`mm` and launch hints also cover them.

### 7. Policy locked by the company on machines

**Already there.** The per-device operator opt-out (`operator_off`), device prefs,
SSH grants with explicit authorization, and owner consent.

**Idea.**

- The company admin publishes a policy that mm enforces for that company's
  sessions only.
- Several companies share a machine, so there is no machine-wide lock across
  companies. This is the key difference from Roam's single device policy.

**Policy content.**

- the harnesses allowed for `start_session`;
- allow and deny lists for MCP servers;
- locked config items (item 6);
- an inbox floor, for example forcing `replies`;
- an `agent_cap` ceiling for Spaces;
- whether transcripts and diffs may be uploaded (items 4 and 5);
- extra secret patterns.

**Hub.**

- `mm_company_policy` (versioned, company admin only) and `GET /policy`, delivered
  with the hint `policy_updated`.
- `hello` carries `policy_hash`. With `required`, the hub refuses hello from an mm
  without the current hash, after a grace period. The refusal is `policy_stale`;
  aliases return it unchanged.
- The hub applies what it owns itself (the inbox floor and the `agent_cap` ceiling),
  so they also bind the Duet, which mm does not govern.

**mm.**

- mm enforces the policy at its own boundaries:
  - it refuses to proxy denied MCP servers;
  - it puts locked items into `context_static`;
  - it refuses `start_session` with a denied harness;
  - it clamps the inbox and uploads.
- `mm doctor` reports "managed by <company>" and any non-compliance.

**Limit, stated honestly.** mm governs Megamind traffic only. It cannot stop a
person from running a harness outside mm.

**Contract.** The policy schema, `policy_hash`, and `policy_stale`/`policy_denied`
in `error.schema.json`.

**Desktop.** Not needed, because mm enforces the policy. Optional: "managed by"
marks.

### 8. Pi Durable executor for long work (assessment)

**Question.** Should mm run its long waits (approvals, requests that wait hours) on
`@earendil-works/pi-durable` as an npm library, independently of Roam?

**What waits today.**

- Requests and delegations: `mm_requests` in the hub, with a state machine, expiry
  and SSE wakes. These are already durable.
- `wait_for` and `read_inbox wait_s`: at most 50 s per call.
- The auto-reply hold: 30 s, in `outbox.json`.
- The onboarding approval token: 10 minutes.
- Headless `pi --mode rpc` sessions under `agent-host`. They survive daemon
  restarts but not a reboot or a crash of the Agent. A session that needs a
  person's yes either holds a process or ends.

**What Pi Durable gives.**

- Turns, tool calls and checkpoints are committed before they are shown.
- Runs resume after a crash.
- Tools can park on a signal with a deadline without holding a process.
- `requestId` deduplication fits the hub's `request_id` replays.
- SQLite storage and an MIT licence.

**Costs.**

- mm is Go, standard library only, built with `CGO_ENABLED=0` into one binary per
  OS. Pi Durable is TypeScript and needs Node ≥ 22.19. It would need a separate Node
  runner that mm installs, supervises and updates. Node is not guaranteed on
  Claude Code and Codex machines or on Windows partner machines.
- It is a harness, not the Pi CLI. It loads none of the Agent's extensions or
  skills, and it needs the user's provider credentials through pi-ai (mm never
  touches `auth.json`). That would be a second, different agent next to the
  upstream Pi CLI.
- It is experimental: its API changes without notice, and the upstream Pi CLI does
  not use it yet.
- There would be two sources of truth (the hub row and the runner's SQLite), with
  hub SSE → `signal()` bridging to keep them in step.

**Hub, mm and contract for the recommended path.**

- Hub: a `needs_approval` request status, if needed.
- mm: wake a fresh session through the existing `inbox_open` path when the answer
  arrives (as strict addressing already does for items whose session ended), with
  the thread and its history (`read_session view=history`).
- Contract: that status.

**Recommendation.** Not now. The long waits are state machines with a person in the
loop, not long model runs.

- Keep the waiting state in the hub and let mm re-wake a session when the answer
  comes. No process is held while waiting, and crash safety comes from the hub's
  database.
- Reconsider when the upstream Pi CLI runs on Pi Durable: `pi --mode rpc` under
  `agent-host` would then become durable without mm changing.
- If a bot that runs for hours is needed before then, build it as an optional Node
  package outside the mm binary. It would use SQLite, the hub as the only source of
  truth, and SSE → signal bridging. It should start Pi-only and stay behind a flag.

**Desktop.** Not needed.
