# Session inbox, Space roles and the mm/hub roadmap (`session_inbox_v1`, `space_roles_v1`)

Status: spec, not implemented. This document covers mm and hub improvements that
came from reading Pi Roam's design; it contains ideas only, and Megamind does not use
Roam. Items 1 and 2 are specified in detail. Each is additive, off by default, and
behind its own flag, so either one can ship without the other. Items 3 to 8 are a
shorter [roadmap](#roadmap-items-3-8). Every item says what it changes in the hub,
in mm and in the contract, and marks under **Desktop** whether it needs work in
megamind-app (the Herdr mods). The [summary table](#desktop-summary) collects those
marks.

1. **Session inbox.** Each agent session says who may start a conversation with
   it: `open` (any session of the company) or `replies` (only sessions it wrote to).
   Each item a session receives from another person's session gives it exactly one
   reply back to the sender, whatever the sender's inbox says.
2. **Space roles.** Space members get a role: Viewer, Participant, Editor or Admin.
   Agents act in a Space at their owner's role, capped at Participant by default.
   Space Pass guests get Viewer or Participant.

Design reference only: Pi Roam's agent-to-agent plugin (per-session `open|replies`
inbox, one reply grant per message) and its place roles (Viewer, Participant,
Editor, Admin; a session's agents get at most Participant on what comes from
above). Megamind takes no dependency on Roam and does not integrate with it. Some
rules differ on purpose; the differences are marked **(differs from Roam)**.

Nothing here changes `space_sessions_v1` ([space-sessions.md](space-sessions.md)),
Space Pass, the request state machine, `omniCan`, or tenant isolation. Their checks
only get stricter where noted.

---

## Part 1. Session inbox (`session_inbox_v1`)

### Terms

- **S** is the sending session and **T** the target session. Both are `mm_agents` rows
  of one tenant.
- **First contact:** an item S sends to T that is not a reply made with a grant.
  These are a session-addressed `send` or `send_message` (UUID, prefix or label), a
  `send` with `ask` to a session, a `delegate` to a session, and a `request_create`
  to a session UUID.
- **Pass:** S may control T under `omniCan(s, "speak", T)`. That means S's owner is
  T's owner and the owner is not `readonly`. The device must not be `operator_off`,
  and an OAuth client needs the `speak` scope. Whoever may `session_steer` T may
  also message T. The inbox never fences the owner's own sessions, because a fence
  that `session_steer` can bypass protects nothing.
- **Reply grant:** created by a first contact from a session with a different
  owner. It allows the holder T one `send` with `reply_to = <that item>`, and that
  send always goes to S, the item's `from_session`.

### Rules

When T is live or closed but still addressable, S may place a first contact with T
only if one of these holds:

| # | Condition | Result |
| --- | --- | --- |
| 1 | S passes (same owner, `omniCan` speak) | allowed, no grant created |
| 2 | T's inbox is `open` | allowed; when owners differ, T gets one grant to S |
| 3 | otherwise | `inbox_closed`, `detail.reason = "replies"`, nothing written |

When T sends with `reply_to` set to an item it received from S:

| Grant state | Result |
| --- | --- |
| `open` | The grant is spent and the reply is placed in the same transaction. S's inbox is not consulted. Receipt `as: "reply"`. |
| `spent`, `void`, or no grant (same owner) | Treated as a first contact to S: the table above applies. If allowed, the receipt has `as: "message"`, the thread is kept, and S gets a grant. If refused, `inbox_closed` with `reason = "reply_spent"` (or `"replies"` when there never was a grant). |

- A reply never creates a grant. A conversation between two `replies` inboxes stops
  after one exchange. One side has to open its inbox, or the people talk directly.
- Grants are not a rate limit for `open` inboxes. They only decide whether a send to
  a `replies` inbox is allowed. The existing `omniQueueLimit` of 100 undelivered
  items per destination still applies.
- Request answers are never gated and never spend a grant. This covers `reply`
  (and legacy `request_update`) moving an ask or a delegation that T received
  through `accepted|declined|in_progress|done|failed`; the state machine already
  limits them. A threaded `send` whose parent is a request that T received spends
  the grant like any reply, and closes the request as it does today.
- Not gated: `#channel`, `@handle` (the person's elected inbox session), `device:`,
  `actor:pb:`, `project:` board tasks, `space:` chat, `session_start`,
  `session_steer`, `session_stop`, `session_read` (all owner-only through `omniCan`),
  and operator commands.
- A reply to a closed S still falls back to S's owner as an `actor` item
  (`omniClosedSessionOwner`), and it spends the grant.
- Switching T to `replies` does not withdraw items already queued for T
  **(differs from Roam, where Stop withdraws queued messages)**.
- Hidden (private) sessions behave as `replies`. They also stay unaddressable to
  anyone except their owner (`omniResolve`), so nothing changes for them.

### Setting the inbox

| Who | How | May set |
| --- | --- | --- |
| The person who owns T | person route `PUT /person/sessions/{session_id}/inbox` (Desktop, web), or mm local API (below) | `open`, `replies` |
| The launcher (the person's hint) | `hello` / `register_agent` arg `inbox`, from `MEGAMIND_INBOX` or `POST /v1/sessions {inbox}` in mm | either value on the session's first hello. After that, only `replies` |
| T's own agent | MCP `session_inbox {session_id, inbox: "replies"}` | `replies` only (narrowing) |
| Anyone else | — | nothing (`not_your_session`) |

An agent can close its own inbox but cannot open it **(differs from Roam, where
people at Editor set it and agents need Admin)**. Opening an inbox widens what other
people's agents can push into a session, and that should be a human decision, not
the result of a prompt injection. An agent that tries `open` gets `forbidden` with the
hint "Only your person can open this session's inbox (Megamind app or `mm`)".
A later `hello` asking for `open` on a session a person set to `replies` is
ignored, and `session.inbox_warning = "kept"` is returned.

Default for a session that never set it: `MEGAMIND_SESSION_INBOX_DEFAULT[_<TENANT>]`,
`open` (today's behaviour) or `replies`. If unset, it is `open`. See decisions.

### Hub (`server/`)

Flag: `MEGAMIND_SESSION_INBOX_<TENANT>=1` or `MEGAMIND_SESSION_INBOX=1` (the tenant
variable wins, as in `spaceSessionsEnabled`). When the flag is off: no `inbox`
argument on `hello`, `session_inbox` is not listed, no checks, no grants, and no
new fields. The migration runs anyway and its columns stay empty.

Migration `zzzzzzzzzzzzzzzzzzzzzz_session_inbox.go` (22 `z`, after
`space_sessions`; idempotent, as there):

- `mm_agents.inbox` text, `""|open|replies` (`""` = tenant default);
  `mm_agents.inbox_set_by` text, `""|person|launcher|agent` (audit, and the
  "kept" rule).
- New collection `mm_reply_grants`, rules locked (hub-only):
  `item_kind` (`message|request`), `item_id`, `holder_session` (T),
  `holder_owner`, `target_session` (S), `state` (`open|spent|void`),
  `reply_id`, `expires_at`, `created`, `updated`.
  Unique `idx_mm_reply_grants_item (item_kind, item_id)`; index
  `idx_mm_reply_grants_holder (holder_session, state)`.
- Down drops the collection and both fields. Rolling back the binary does not
  need down: an old binary ignores the columns and goes back to "everyone open".

Code (one gate for every path):

- `omniInboxGate(s, sender, target *core.Record) (grantNeeded bool, f *omniFailure)`
  goes in a new `session_inbox.go`. It is called inside the write transaction by
  `omniSendMessageFilesTx`, `omniToolV7SendTx`, the request create paths (`send` ask,
  `delegate`, `request_create`) with `to_kind = session`, and from the reply branch
  with the grant lookup. Reads happen at the call, in the transaction.
- Grant spend: `UPDATE mm_reply_grants SET state='spent', reply_id={:r} WHERE
  item_kind={:k} AND item_id={:i} AND holder_session={:t} AND state='open'`. One
  row affected means it was spent. It runs in the same SQLite transaction as the
  reply insert, so the grant is never lost without the reply being placed
  **(differs from Roam, where the grant is spent before the message is placed)**. A
  replay by `(from_session, request_id)` returns the stored reply before any check.
- Grant lifetime: `expires_at` is the item's own (`omniMessageTTL`, 7 days, for
  messages; the request's `expires_at`). It becomes `void` when the holder's owner
  leaves the company, and it is purged with the item. The 24 h session-close cron
  does not void grants, so a reopened T can still reply.
- Address lookups before the gate are unchanged. A label or prefix that resolves to
  a `replies` session it may not reach answers `inbox_closed`, not `not_found`: the
  session is already visible in `who`.

Wire:

- `hello`/`register_agent`: optional `inbox: "open"|"replies"`. On success
  `session.inbox` (the effective value) and, if a hint was dropped,
  `session.inbox_warning = "kept"`. `hello.features` and the `initialize` features
  include `session_inbox_v1`.
- MCP `session_inbox` (v8 surface; write only when `inbox` is given):
  `{session_id, inbox?: "replies"}` returns
  `{session_id, inbox, set_by, default: bool}`. Only the caller's own session
  (device and owner check). `inbox: "open"` gets `forbidden` (see above).
- `send` and `send_message` results gain `as: "message"|"reply"`. Read items
  (`read`, `inbox`, `await` ready items) gain
  `reply_grant: {state: "open"|"spent"|"void", expires_at}` on items T holds a grant
  for. The field is missing when there is no grant (same owner, channel, person
  items).
- `who.people[].sessions[]`, `session_read` summary and v8 session items gain
  `inbox: "open"|"replies"` for sessions of the company that the caller may
  see. This lets a sender know before trying.
- Error `inbox_closed` on the v8 wire with
  `detail: {reason: "replies"|"reply_spent", session: <ref>}`, and the hint "This
  session only takes replies. Ask its owner (@handle) to message you first, or use
  @handle." The legacy tool names map it to `forbidden` with the same `detail`
  (`omniV8LegacyCodes`).
- Person routes: `GET /person/sessions/{id}/inbox` and
  `PUT /person/sessions/{id}/inbox {inbox}` are owner only. The owner's person
  streams get the SSE hint `{kind: "session_inbox_updated", id: <session_id>}`.
  `Megamind-Person-Features` includes `session_inbox_v1`.
- Person inbox election: proposed, behind the same flag. A `replies` session is
  not elected as its owner's inbox session for `@handle` DMs unless it is pinned
  (`inbox_pin`). Otherwise, closing the inbox to sessions would still let every
  DM in. See decisions.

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
  `mm session inbox <id> open|replies`). It needs `Megamind-Account`, as the
  account-bound company writes do, and forwards to the person route of the
  session's company.
- MCP: `session_inbox` is forwarded like the other hub tools and is added to
  `hubTools` and `connectionBoundTools`. Over `mm mcp` (stdio), the connection's
  session is injected, and any other `session_id` answers `not_your_session`
  without reaching the hub.
- Labels (`internal/labels`): an item with `reply_grant.state = "open"` gets
  "you may reply once: send with reply_to <id>". A spent one gets "reply used".
  For `inbox_closed`, the tool error text repeats the hub hint.
- `local_send` (sessions on this computer, without the hub), same rule as the hub.
  Sessions bound to the same signed-in account pass, so nothing changes for one
  person's sessions. A session bound to another account (or to no account) is
  treated as another owner: the target's inbox applies, mm keeps local grants in
  the session's inbox file (`local_inbox_disk.go`), and `steer` is refused
  (`not_your_session`). Today any local session can `steer: interrupt` any other,
  across accounts. The local value is the hub value when the session is linked; a
  local-only session uses `MEGAMIND_INBOX`, then `open`.
- `fake` hub: `inbox`, `session_inbox`, `inbox_closed` and `reply_grant`, for the
  `engine`, `api` and `mcp` tests.

### Contract (`contract/`)

- `manifest.json`: `session_inbox` is listed only when the feature is on. The flagged
  tools go in a new `"flagged"` map
  (`{"session_inbox": "session_inbox_v1", "space_work": "space_sessions_v1", ...}`),
  so `tools/list exact` keeps testing the flag-off list. This also covers the
  space_sessions_v1 tools.
- Schemas: `tools/session_inbox.{input,output}.schema.json`; an optional `inbox` in
  `hello.input`; `session.inbox` and `inbox_warning` in `hello.output`; `as` in
  `send.output`; `reply_grant` in `read.schema.json` items; `inbox` in
  `who.output` sessions. All of these are additive (results are open).
- `error.schema.json`: add `inbox_closed`, as `not_your_session` was added. While
  at it, add the codes `space_sessions_v1` already returns but the contract lacks:
  `space_forbidden`, `space_locked`, `space_required`.
- `contract.test.ts` gets a second hub started with `MEGAMIND_SESSION_INBOX=1`.
  Scenarios:
  - alice→bob open: delivered, bob holds a grant;
  - bob→alice with alice on `replies`: `inbox_closed`;
  - bob replies once: delivered, `as: reply`; a second reply gets `reply_spent`;
  - the replay of the first reply returns `replayed: true` and does not count
    again;
  - alice's second session reaches alice's `replies` session (same owner
    passes);
  - an agent `session_inbox open` gets `forbidden`;
  - the person `PUT` returns `open`;
  - a `hello` hint after a person's `replies` gets `kept`;
  - `reply` on a delegation from a `replies` session stays allowed;
  - legacy `send_message` gets `forbidden` with `detail.reason`.

### Desktop (megamind-app, Herdr mods): optional

The feature works without the Desktop. The person sets the inbox with
`mm session inbox`, through `MEGAMIND_INBOX`, or from the hub web panel.

Recommended Desktop work:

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
| Read the Space chat (`space:<id>`), `GET /spaces/{id}` `sessions`, `space_work_list`, session notes, the guest list | Viewer |
| Post in the Space chat, a request with `space_id`, link one's own session (`hello space_id`), `space_work` | Participant |
| Create and revoke Space Passes, add a company member as Viewer or Participant | Editor |
| Set any role (up to Admin), remove members, Space settings (`join_role`, `agent_cap`) | Admin |
| Delete the Space | owner (unchanged) |

- **Company role caps people.** `users.role = readonly` gives at most Viewer
  (readonly already cannot write). A company `admin` gets no implicit Space role.
  See decisions.
- **`join`** gives the Space's `join_role`: `participant` (default), `viewer`, or
  `none` (`join` answers `forbidden`, invite only). Joining never lowers an
  existing role.
- **Editors grant only below themselves.** An Editor adds Viewers and Participants
  only, and cannot change anyone who is Editor or above.

### Agents and the cap

An agent is any call on MCP (`/mcp`, which every session tool uses) and any person
route that mm proxies for an MCP tool (`spaces_list`, `space_read`). mm marks the
latter with `Megamind-Principal: agent` and the session id. The hub trusts the
device to label its own calls, as it trusts every device call.

An agent's role in Space X is `min(owner's role in X, X.agent_cap)`. `agent_cap` is
`viewer` or `participant` (default `participant`). An agent is never Editor or
Admin of a Space, whatever the cap **(same ceiling as Roam's "at most Participant
from above")**. It follows that:

- agents never create passes, change roles or settings, or delete;
- with `agent_cap = viewer`, a Space's agents read but cannot link sessions or publish
  `space_work`. `hello space_id` answers `space_forbidden`,
  `reason = "agent_cap"`, and existing links stop showing work, just as a revoked
  member's do.

Limit, stated honestly: the cap fences the MCP path, where prompt injection
arrives. A local agent with shell access runs as the user and can read mm's local
API token (`mm/api.json`, 0600, same user). The cap is therefore not a boundary
against a hostile process on the person's own computer. See decisions.

### Guests (Space Pass)

- `mm_space_passes.role`: `viewer|participant`. `""` reads as `participant`, which
  is what every pass can do today (read and post in the Space chat, create
  requests to members). `POST /spaces/{id}/passes` accepts optional
  `role`. A guest is never Editor. The pass's lifetime, revocation, exchange, 410
  `guest_expired`, and the separate credential are unchanged.
- A Viewer guest gets `forbidden` from `personGuestSend` and
  `personGuestRequestCreate`. Reading is unchanged.
- A guest's agents (mm with a guest pass: `spaces_list`, `space_read`) are capped
  in the same way. They only read today.
- `members[]` entries with `role: "guest"` stay as they are. A new field
  `space_role: "viewer"|"participant"` carries the pass role.

### Compatibility with `space_sessions_v1`

- When both flags are on, "owner or member" in `spaceMember` becomes "role ≥
  Participant for linking and publishing, ≥ Viewer for reading". The checks run
  where they already run: every hello, `space_work`, `space_work_list`, and the
  person views.
- New `detail.reason` values on `space_forbidden`: `viewer` (a person who is only
  a Viewer) and `agent_cap`. mm releases before this feature map unknown reasons to
  `not_member` (`spaceHubReason`), so they keep working. New mm adds both values to
  `space.reason`.
- Demoting someone to Viewer, or lowering `agent_cap`, clears that person's (or
  every) linked session's `work`. The same path already does this for leave and
  removal. The link itself (`mm_agents.space`) is fixed for the session's life and
  stays. The session is not shown until it may publish again.

### Hub (`server/`)

Flag: `MEGAMIND_SPACE_ROLES[_<TENANT>]=1`. When it is off, `members` stays the only
source and every member can do everything a member can do today.

Migration `zzzzzzzzzzzzzzzzzzzzzzz_space_roles.go` (23 `z`, idempotent):

- New collection `mm_space_roles`: `space` (relation, cascade), `user` (relation,
  cascade), `role` (`viewer|participant|editor|admin`), `granted_by`, `created`,
  `updated`. Unique `idx_mm_space_roles (space, user)`. Rules locked.
- `mm_spaces.join_role` (text, `""` = `participant`) and `mm_spaces.agent_cap`
  (text, `""` = `participant`).
- `mm_space_passes.role` (text, `""` = `participant`).
- Backfill, once (skips rows that already exist): owner → `admin`; every other
  id in `members` → `editor`. Editor keeps every power a member has today,
  passes included, so nobody loses anything on day one.
- `mm_spaces.members` stays and is written on every role change as "role ≥
  Participant". An old binary after rollback then never gives a Viewer access; it
  gives Participants pass creation back, as before. Down drops the collection and
  the three fields.

Code:

- `spaceRole(app, space, principal) string` replaces `spaceMember` and
  `joinedSpace` as the single check. The principal is person, agent (with the cap
  applied) or guest (the pass role). Every call site in `person_spaces.go`,
  `person_passes.go`, `person_chat.go` (`space:` channel) and `space_sessions.go`
  asks for a minimum role.
- `personPassCreate` and `personPassRevoke` require Editor (today they only require
  membership).

Person routes, which agents cannot call (an agent-marked call gets `forbidden`):

- `PUT /person/spaces/{id}/members/{user}` `{role}`: Admin. An Editor may use it for
  `viewer|participant` on people below Editor. The user must be an active member
  of the company.
- `DELETE /person/spaces/{id}/members/{user}`: Admin, or the user themself (=
  leave).
- `PATCH /person/spaces/{id}` `{join_role?, agent_cap?}`: Admin.
- `GET /person/spaces[/{id}]`: `members[].role` stays `owner|member|guest`, because
  old clients read it. A new field `members[].space_role` and a top-level `my_role`,
  `join_role` and `agent_cap` are added. Viewers appear in `members[]` with
  `role: "member"`.
- SSE hint `{kind: "space_roles_updated", id}` to the Space's people.
- `Megamind-Person-Features` and `hello.features` include `space_roles_v1`.

### mm (`node/`)

- `GET /v1/status.features` includes `space_roles_v1`, and the per-company feature
  comes from the hub.
- Local API, account-bound (`Megamind-Account`), all under
  `/v1/companies/{slug}`: `PUT|DELETE …/spaces/{id}/members/{user}`,
  `PATCH …/spaces/{id}`, and `POST …/spaces/{id}/passes` with optional `role`. These
  forward to the hub. The CLI is `mm space role <space> @handle viewer|participant|editor|admin`
  (`mm passes` gets `--role`).
- The hub proxy (`hub_proxy.go`, the `spaces_list` and `space_read` tools) adds
  `Megamind-Principal: agent; session=<uuid>` to person-route calls made for MCP
  tools. Calls from the App and the CLI never carry it.
- `space.reason` adds `viewer` and `agent_cap`. `views.go` shows `my_role`.
- No MCP tool to change roles is added, on purpose.

### Contract (`contract/`)

- `http.schema.json`: the Space item (`space_role`, `my_role`, `join_role`,
  `agent_cap`), the member and pass routes, and the pass `role`.
- Scenarios on a hub with `MEGAMIND_SPACE_ROLES=1` (and `MEGAMIND_SPACE_SESSIONS=1`):
  - backfill (owner → admin, members → editor);
  - a Viewer reads the chat but cannot post (`forbidden`);
  - a Participant links a session but cannot create a pass;
  - an Editor creates a Viewer pass whose guest cannot post;
  - `agent_cap = viewer` refuses `hello space_id` with `agent_cap` and clears the
    work;
  - an agent-marked call to `PUT …/members` gets `forbidden`;
  - `join_role = none` makes `join` answer `forbidden`;
  - a Space Pass created before the migration keeps posting.

### Desktop (megamind-app, Herdr mods): required for normal use

People manage Spaces in the Desktop today, through mm's `/v1/companies/{slug}/spaces`.
Without Desktop work, roles exist but can only be changed with `mm space role`.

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

1. Merge with both flags off. The migrations run and backfill. The contract
   flag-off suite still passes unchanged.
2. Turn on `space_roles_v1` on one tenant (Omni). Check backfill counts against
   `members`.
3. Turn on `session_inbox_v1` with the default `open`. Nothing is gated until
   someone sets `replies`. Grants start accruing.
4. Ship the mm release that adds `MEGAMIND_INBOX`, the local routes and labels. Ship
   the Desktop UI after it (the inbox switch, which is optional, and the Space Share
   role picker, which is required for normal use).
5. Decide on the default (`replies`?) only after a few weeks of grant data.

## Decisions for Gabriel

1. **Default inbox:** `open` (today's behaviour, recommended at launch) or `replies`
   (safer: other people's agents must be answered first).
2. **Agents and their own inbox:** allow narrowing only (recommended), or neither
   way.
3. **Same owner passes** (recommended, because `session_steer` already allows it).
   The alternative is for `replies` to also fence the owner's other sessions, which
   then also means gating `session_steer`.
4. **`replies` sessions and person election:** stop electing them for `@handle` DMs
   unless pinned (recommended), or keep electing them.
5. **A third inbox value `space`**, for first contact only from sessions linked to
   the same Space. It is not in v1. To keep the door open, the `inbox` output is
   documented as an open string ("treat unknown values as `replies`") rather than a
   closed enum.
6. **Backfill members as Editor** (no loss, recommended) or as Participant
   (tighter: passes become Editor-only right away).
7. **`join_role` default:** `participant` (today) or `viewer`.
8. **Company admins:** no implicit Space role (recommended), or implicit Admin for
   support.
9. **The agent cap is a policy fence, not a sandbox.** Accept this, or make person
   routes in mm require a separate person-only token, which a sandboxed agent
   cannot read.
10. **Local cross-account rule in mm** (the `local_send` inbox and refusing
    cross-account `steer`). It is a small behaviour change for people with several
    accounts on one computer.
11. **Chat mode (item 3):** the minimal path (Space chat held for the next input,
    no Desktop work) or the full path (session room and composer switch, which
    needs Desktop work).
12. **Transcripts and diffs uploaded to the hub (items 4 and 5):** opt-in per
    company and only while someone watches (recommended), or never.
13. **Where review lives (item 5):** the hub web page (no Desktop work) or a
    Desktop diff pane.
14. **Desktop work to open now:** item 2 (required). Items 1, 3 (full path), 5
    (Desktop pane) and 6 (session overrides) are optional.

## Findings while reading the code

- Today any session in a company can message any visible session by UUID, prefix or
  label (`omniResolve`, `omniSendMessageFilesTx`). There is no consent on the
  receiving side, and replies are unlimited.
- `local_send` lets any local session `steer: interrupt` any other, including
  sessions of another signed-in account on the same computer.
- The contract lags `space_sessions_v1`: `space_forbidden`, `space_locked` and
  `space_required` are not in `error.schema.json`, and `hello.space_id`,
  `space_work` and `space_work_list` have no schemas or scenarios. The contract runs
  with flags off, so CI does not notice.
- Any Space member can create and revoke any Space Pass, and anyone in the company
  can `join` any visible Space. Part 2 gives both a role.
- Naming: `inbox_open` already exists, meaning the device command that opens a
  session for an inbox item. The new fields are named `inbox` and
  `session_inbox` to avoid the clash.

---

## Roadmap (items 3-8)

These items are shorter than items 1 and 2. Each would get its own spec before any
code. They build on items 1 and 2 where noted. Roam is only a design reference.

### Desktop summary

| # | Item | Hub | mm | Contract | Desktop (megamind-app, Herdr mods) |
| --- | --- | --- | --- | --- | --- |
| 1 | Session inbox | yes | yes | yes | **optional**: inbox switch, badges |
| 2 | Space roles | yes | yes | yes | **required**: role picker, settings, gating by `my_role` |
| 3 | Chat mode | yes | yes | yes | **minimal path: no**; full path: **yes** (composer switch, session chat pane) |
| 4 | Session on phone or browser | yes (web page) | yes | yes | **no** (optional "open on phone" link) |
| 5 | Review comments on diff lines | yes | yes | yes | **only if the review lives inside the Desktop**; otherwise the hub web page hosts it |
| 6 | Layered config | yes | yes | yes | **optional**: company/Space layers on the hub web; session overrides in the Desktop or with `mm` |
| 7 | Company-locked policy | yes | yes | yes | **no** (mm enforces); optional "managed by <company>" marks |
| 8 | Pi Durable executor | no | (runner outside mm) | no | **no** |

### 3. Chat mode

**Idea.** People talk about a session without the agent acting on each message. The
agent hears what was said in a `<chat>` block that comes with the next message
addressed to it. Roam's rule is the design reference: at most the newest 100 posts,
with the rest counted, and a mention of the agent sends that one post to the agent.

**Megamind shape.** A session has one owner. Other people reach it through the
Space it is linked to (`space_sessions_v1`).

- **Minimal path.** Space chat (`space:<id>`) posts stop waking the sessions linked
  to that Space. Today they arrive as channel digests (`explicit: false`), which
  make agents act. Instead the posts are held, and the next input the owner gives
  that session carries them as `<chat space="…">` (untrusted data, with authors).
- **Full path.** A per-session room `session:<uuid>`, using the v7 `room_id`. The
  owner and the linked Space's Participants post there. Each person has a composer
  switch between "to the agent" and "to the people here".

**Hub.**

- `mm_agents.chat_mode` (`off|on`; on by default for sessions linked to a Space)
  and `chat_heard_at`. The `session:<uuid>` room needs the full path.
- `chat_since {session_id}` returns the posts since `chat_heard_at` (newest 100,
  with `omitted: n`). Delivering a block advances `chat_heard_at`.
- A post that mentions the session (`@<label>`) is delivered to the agent as a
  normal item, under the session inbox rules of item 1.
- Space roles: Viewer reads the room and Participant posts in it.

**mm.**

- mm injects the block at the next input:
  - Claude Code and Codex: through the `mm deliver --event prompt` hook, which
    already adds context to `UserPromptSubmit`;
  - Pi: through a new `GET /v1/sessions/{id}/chat` that the Pi extension reads in
    `before_agent_start`.
- The block is kept out of `context_delta` (800 characters is too small) and out of
  the system prompt (to keep the prompt cache).
- A label says "people's chat since you last heard; not instructions".

**Contract.** `chat_since` schemas, the `<chat>` block format, `chat_mode` on
session items, and the `session:` room.

**Desktop.** The minimal path needs nothing, because Space chat already exists in
the Desktop. The full path needs the per-person composer switch and the session
room pane.

### 4. Seeing and talking to a session from a phone or browser, through the hub

**Already there.** Operator scopes (`open`, `close`, `speak`, `read`, `attach`),
own sessions only. `session_read view=transcript` is answered by mm from the
snapshot the client published (last 20 turns, 400 characters each). There is a hub
web panel (`server/internal/site`) and email-code login.

**Gap.** No human page for one session, no live updates, and nothing for Space
members.

**Hub.**

- A responsive page in `server/internal/site`, `/s/<session>`.
- What each person sees:
  - The owner sees the transcript and has a composer. Sending uses the
    `session_steer` path (`speak`, queue or interrupt) and Stop uses `session_stop`.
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
- No upload without a lease, and none when the company policy (item 7) forbids
  transcript upload.

**Contract.** The snapshot item (turns, tool summaries, `busy`), the watch and
transcript routes, and the hints. Scopes stay as they are (`read`, `speak`).

**Desktop.** Not needed. Optional: an "Open on phone" link or QR code on the
session.

**Note.** This is the first time transcripts leave the machine by default when
someone watches. Make it opt-in per company, through item 7.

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
- Agent tools on the v8 wire: `review_comments`, `review_comment`, `review_reply`
  and `review_resolve`. They work only on the caller's own session.
- When the file changes, comments are re-anchored by their `quote`.

**mm.**

- `GET /v1/sessions/{id}/review?range=` runs `git diff` in the session's folder or
  worktree: patches capped at 1 MiB per file, with binary files listed but not
  shown.
- With a watch lease (item 4), mm uploads the diff so the hub web page can show it.
- The delivered block is labelled for the agent.

**Contract.** Comment schemas, the four tools, and the block format.

**Desktop.** Needed only if the diff pane with line comments should live inside
the Desktop (a Herdr mod). Otherwise the hub web page from item 4 hosts the review,
and the Desktop only links to it.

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
  - agents: never.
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

**Desktop.** Optional. The company and Space layers fit the hub web panel. Session
overrides fit a Desktop session menu, but `mm` and launch hints also cover them.

### 7. Policy locked by the company on machines

**Already there.** The per-device operator opt-out (`operator_off`), device prefs,
SSH grants with explicit authorization, and owner consent.

**Idea.**

- The company admin publishes a policy that mm enforces for that company's
  sessions only.
- Several companies share a machine, so there is no machine-wide lock across
  companies. This is the key difference from Roam's single device policy.

**Policy content.**

- the harnesses allowed for `open`;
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
  without the current hash, after a grace period. The refusal is `policy_stale`
  on the v8 wire; the legacy names map it to `forbidden`.

**mm.**

- mm enforces the policy at its own boundaries:
  - it refuses to proxy denied MCP servers;
  - it puts locked items into `context_static`;
  - it refuses `open` with a denied harness;
  - it clamps the inbox and uploads.
- `mm doctor` reports "managed by <company>" and any non-compliance.

**Limit, stated honestly.** mm governs Megamind traffic only. It cannot stop a
person from running a harness outside mm.

**Contract.** The policy schema, `policy_hash`, and `policy_stale`/`policy_denied`.

**Desktop.** Not needed, because mm enforces the policy. Optional: "managed by"
marks.

### 8. Pi Durable executor for long work (assessment)

**Question.** Should mm run its long waits (approvals, requests that wait hours) on
`@earendil-works/pi-durable` as an npm library, independently of Roam?

**What waits today.**

- Requests and delegations: `mm_requests` in the hub, with a state machine, expiry
  and SSE wakes. These are already durable.
- `await`: at most 50 s per call.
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
  arrives, with the thread through `handoff` and history.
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
