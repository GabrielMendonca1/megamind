# Wire contract: accounts, companies and computers

What `mm`, the Desktop, the Agent and personal agents can count on. The
server holds the accounts and the companies in one process
([one-server.md](one-server.md)); a company's routes are under `/api/<slug>`.
Section numbers are kept because the code cites them.

| Party | What it is |
|---|---|
| **server** | `server/`: accounts, companies, memberships, invites, sign-in, and each company's messages, sessions, projects and ops manual. |
| **personal agent** | An assistant of a person (Claude's Duet, Muse, Dots…) connected to the server's MCP address. |
| **mm** | `node/`, on each computer. |
| **Agent** | The Pi runtime with `extensions/megamind`. |

## 0. Decisions (settled by Gabriel)

| # | Decision |
|---|---|
| D1 | One account per person on a server. It is the only sign-in for every company there. |
| D2 | Only the operator of the server creates companies. |
| D3 | Auto-open is on for project items. Items without a project open only after the device has a base folder. |
| D4 | All GitHub org repos are projects. Any creator can hide or add a repo. |
| D5 | Equal authority. `owner` and `creator` have the same work rights, deploy included. Only `owner` invites, removes, changes roles and closes the company. No approval step. |
| D6 | Messages, files, code, local paths and AI credentials never reach another company. |

## 1. Identifiers and encoding

| Name | Format | Notes |
|---|---|---|
| `account` | `acc_` + 20 base32 | The server creates it. It is immutable and never reused. |
| `slug` | `^[a-z][a-z0-9-]{1,30}$` | Immutable, never reused. Reserved: `www api app id personal none custom me health companies invites hubs pessoal session direct request chat actor device dm`. |
| `user` | PocketBase id | One per (company, account). |
| `project_id` | `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$` | Legacy ARCA and Omni keys stay valid. New ids are lowercase. |
| `vm` | `^[a-z0-9][a-z0-9-]{0,31}$` | The ref is `<slug>:<vm>`. |
| `rev` | int64 | The company increments it for each change of a membership. |

Times are RFC 3339 UTC with milliseconds. Errors of a company's routes use
`{"error":{"code":"<code>","message":"…","detail":{…}}}` (optional `detail`),
as defined by `contract/schema/error.schema.json`. Status codes do not change.
For `feature_disabled` (501), `error.detail` carries `feature` and `flag`;
`flag` is also sent at the top level for older mm versions. An SSH key conflict
(409 `ssh_key_exists`) mirrors `error.detail.fingerprint` at the top level.

**Exceptions.** The account API (`/api/me`, `/api/companies`, `/api/invites`)
and the App-to-mm loopback API use flat errors:
`{"error":"<code>","message":"…"}`. Company exceptions are:

- `/oauth/{register,authorize,token}` retains the OAuth protocol's string
  `error` (including errors in redirects). MCP protocol errors retain JSON-RPC
  format; MCP tool failures still use the tool error envelope.
- `POST /telemetry` retains its documented flat desktop error codes for
  frozen App 2.0.114.

**Paths.** `/me/companies` returns `api_prefix`, `mcp_url` and `events_url` for each company. Clients always use those.

**Session privacy.** A company's records are never served raw. Hidden sessions
are not shown to other users by `list_sessions`, `get_status` or session
history.

A device bearer is 32 random bytes, encoded as unpadded base64url. `credential_hash` = lowercase hex SHA-256 of that **ASCII string**, which is the same rule as `enrollment.ts:186` today.

## 2. Sign-in

### 2.1 OIDC basics

- The issuer is the server's address. Discovery and JWKS are at the standard paths.
- Keys are Ed25519 and the algorithm is `EdDSA`. `megamind rotate-key` keeps the old public key in the JWKS for 7 days.
- Verifiers pin `iss` and `alg`, cache JWKS for 10 min, and refresh once on an unknown `kid`.
- Only the authorization code flow with PKCE S256 is allowed. Every request of `mm` needs `state` and `nonce`.

| client_id | Who | Redirect |
|---|---|---|
| `megamind-app` | desktop | `http://127.0.0.1:<port>/callback` (RFC 8252) and `megamind://auth/callback` |
| registered at `/register` | personal agents | exactly one the client registered: https, or this computer ([one-server.md](one-server.md#personal-agents)). No `openid` or `nonce`; the token opens only the MCP address. |

### 2.2 Browser

One cookie, `__Host-mm_session` (90 days, `HttpOnly`, `Secure`, `SameSite=Lax`),
signs a browser in to every page of the server: the account, each company, the
approval of a computer and the consent of a personal agent. A request
with an `Authorization` header never falls back to the cookie, and a
cross-origin request without one is refused.

### 2.3 Sessions and refresh

- **Session families.** Each `client_id` login creates its own session family. One family holds one live refresh token (90 days, rotated on use).
- **Serialized refresh.** Refresh is serialized for each family, and the successor token is saved before the response.
- **Lost response.** A spent refresh token works once more within 60 s, while its successor was never used. Any other reuse revokes the family, and the app must sign in again.
- **"Sair de todos os lugares"** ends every browser session, token family and computer of the account, in every company, before it answers. Memberships do not change.
- **Access tokens.** They are opaque, live 15 min, and are valid only for the account API.

### 2.4 Code, link, password

- **Code by e-mail.** 6 digits, 10 min, bound to one browser and one normalized e-mail. The server stores only a hash. A use consumes it; a resend replaces it without resetting the attempts.
  - Sends: 5 per hour for each e-mail, 20 for each address.
  - Tries: 10 for each code, 50 per hour for each e-mail, 200 for each address.
- **Link.** Printed by the operator (`megamind login-link`). 15 min, one use, spent by a button and not by opening it.
- **Password.** Optional; the person sets it on the account page within 10 min of signing in, and that ends their other browsers. 10 failures per hour for each e-mail and 50 for each address. The block does not stop codes and links. There is no reset: sign in with a code or a link and set another.
- Responses never show whether an e-mail has an account.

## 3. Account API (account bearer, `/api`)

| Route | Who | Notes |
|---|---|---|
| `GET /me` | any account | `{id, email, name}` |
| `GET /me/companies` | any account | `[{slug, name, mcp_url, events_url, api_prefix, role, state}]`. P4 gets `[]`. Only companies with `state=active` are listed. |
| `POST /me/companies/<slug>/devices` | members | Registers a computer, §5. |
| `DELETE /companies/<slug>` | owner | `{confirm:"<slug>"}` → `204`. The company answers `410` from then on. Its files stay for the operator. |
| `GET /companies/<slug>/members` | members | `[{account, email, name, role, joined}]` |
| `POST /companies/<slug>/invites` | owner | `{email?, role}` → `{id, code, url, expires_at}` |
| `GET /companies/<slug>/invites` | owner | `[{id, email, role, expires_at, used_at}]`. Codes are not shown again. |
| `DELETE /companies/<slug>/invites/<id>` | owner | Revokes the invite. |
| `POST /invites/<code>/accept` | any account | Errors: `invite_invalid`, `email_mismatch`, `company_inactive`. |
| `PATCH /companies/<slug>/members/<account>` | owner | `{role}`. Error `last_owner`. |
| `DELETE /companies/<slug>/members/<account>` | owner, or the member (leave) | Error `last_owner`. |

A company is created by the operator: `megamind company add <slug> --owner <email>`.

### 3.4 Invites

- The code has 128 bits. The server stores only its hash. An invite lives 7 days, is used once and can be revoked.
- If the invite has an email, it must match the verified email of the account.
- **Acceptance** is one transaction, and works only while the company is `active`. It:
  1. consumes the invite;
  2. checks that the inviter is still `owner`;
  3. creates the membership.
- Acceptance never changes the role of an existing member. In that case it only consumes the invite.
- Owner-count checks lock the company row. They run in series with role changes and removals.

## 4. Membership

The account API and the company agree when a request answers: the company is
called inside the same transaction ([one-server.md](one-server.md)).

### 4.4 Removal (one transaction of the company)

1. Set `mm_members.state='removed'` and store the new `rev`.
2. Set `revoked_at` on every `mm_devices` row of the user. This also covers OAuth refresh grants, because `mm_oauth_refresh` is keyed by device.
3. Delete the `mm_oauth_codes` of the user. Also delete the `mm_device_enrollments` that the user approved and that no device claimed yet. Unapproved enrollments have no user and need no action.
4. Cancel the queued or running `mm_device_commands` of the user.
5. Revoke the `mm_operator_grants` of the user.
6. Set `closed=1` on the `mm_agents` rows and release the task claims.
7. End what the person's agents are running on the company's machines (§9.2), after the commit.

**After the commit** the company closes the user's live SSE and MCP streams.

**Status codes after removal.**
- A revoked OAuth refresh token returns `400 invalid_grant`, as RFC 6749 §5.2 requires.
- Bearers, SSE and work routes return `401` or `403`.

**Checks on every path.** `omniPrincipal`, `omniBrowserUser`, SSE, credential issue and every work mutation check the current active membership. A work mutation and a credential issue check it again **inside** their write transaction.

### 4.5 Roles

| Role | Rights |
|---|---|
| `owner` | All work rights; invites, removes, changes roles, connects GitHub, deletes projects, sees everybody's computers, closes the company. |
| `creator` | All work rights, including deploy, project writes and manual writes. |

"Any creator" in this contract means any active member, owner or creator.

- The operator can also make a member read-only (`users.role = readonly`, `megamind admin`): that person reads, and writes nothing.
- **Operator OAuth scopes** (`owner`, `open` and others) stay restrictions on one credential. They are not member roles.

## 5. Registering a computer

```
POST /api/me/companies/<slug>/devices      (account bearer of megamind-app)
{ "credential_hash": "<hex>", "label": "<host> Megamind" }
→ 200 { "device_id", "user", "role" }
```

The computer makes the bearer and sends only its hash. In one step the server
checks the token, the membership and the hash, and creates the device (365
days, `source=exchange`).

- Repeating the call returns the same device, so a lost answer is safe.
- A hash that belongs to another device or enrollment: `409 conflict`.
- Errors: `invalid_token` (401), `not_a_member` (403), `invalid_request` (400), `rate_limited` (429, more than 10 per hour for each person and company).

A program without a browser uses a code: `POST /api/<slug>/devices/enrollments`,
the person approves it at `/companies/<slug>/devices`, and the program polls
(`contract/schema/http.schema.json`).

## 6. Agent company files (app → Agent, local)

- The folder is `~/.config/megamind/accounts/<account>/companies/`, created by the app.
  - On macOS and Linux it has mode 0700 and the files 0600.
  - On Windows the folder ACL allows only the current user.
- Files are regular files, written atomically (temp file + rename).

```json
{ "slug": "arca", "name": "ARCA", "account": "acc_…",
  "mcp_url": "https://…/api/arca/mcp", "events_url": "https://…/api/arca/events",
  "token_file": "/Users/x/.config/megamind/accounts/acc_…/companies/arca.token" }
```

- **Active account.** `~/.config/megamind/active.json` holds `{account}`, `{signed_out: true}` or `{personal: true}`.
- **Agent.**
  - It loads only the folder of the active account.
  - It picks a profile by `slug`, not by the name of the parent folder.
  - When `active.json` exists, it ignores the legacy ARCA and Omni paths.
- **Sign-out or account switch.** The app:
  1. stops the Agent runtimes of the old profiles;
  2. revokes their devices on each hub through `POST /api/<slug>/devices/self/revoke`, a new route that uses the device bearer and revokes only that device. The route is idempotent. For a device that was already revoked, the bearer still matches the stored hash, and the hub returns `200 {"revoked": true}`. Only an unknown bearer gets `401`;
  3. deletes the files;
  4. writes `active.json`.
- **Offline sign-out.** If the device revoke cannot reach the hub, the sign-out is local only.
  - The app keeps the device bearer in the OS keychain, marked "revogação pendente". It uses that bearer only for `devices/self/revoke`, and it retries until that call succeeds.
  - The Agent files are deleted at once.

## 7. Device prefs (app → hub, device bearer)

Paths never leave the computer. The hub stores only what routing needs.

```
PUT /api/<slug>/me/device-prefs { "auto_open": "projects"|"all"|"off", "home_set": bool, "os": "darwin"|"win32"|"linux" }
GET /api/<slug>/me/device-prefs → same
```

- Prefs are kept for each device, in `mm_device_prefs(device PK, auto_open, home_set, os, updated)`.
- A device with no row counts as `auto_open=projects` and `home_set=false` (D3). The app writes its prefs right after enrollment and on every change.
- At launch, the app checks its own local `auto_open` and base folder again, and refuses with `auto_open_off` or `home_not_set`.
- The base folder and the project-to-folder map stay in the app storage of each device.
- This replaces env `MEGAMIND_INBOX_HOME`.

## 8. Inbox open command (hub → app)

**Person inbox delivery.** For a DM, reply, or request addressed to a person, the project is context, not a routing filter. The hub first picks the recipient's live session that sent the thread origin, if there is one. Otherwise it picks across the recipient's projects: `inbox_pin` overrides activity (the latest pin wins), then most recent `last_input_at`, most recent `last_seen`, and lowest session record ID. Without a pin, a session that has never reported input is ineligible unless it sent the thread origin. Live means not closed and seen within the idle window (10 minutes). Desktop App chat can still show notifications but cannot take the item as an agent session. Device addresses and channel wakes keep their own routing rules. A send to a known, explicitly closed session ID is stored as a person-addressed item for that session’s owner; an unknown or hidden session ID is not resolved.

Personal panes register with `hello` using `hidden: true` and `agent_protocol: "v7"` (use `project_id: "unscoped"` if there is no project). They report actual user input with `last_input_at` and refresh presence like other sessions. They can take their owner's person items, but their identities are not shown to other users or disclosed in send receipts. Device-addressed items never go to a Personal pane. Request replies and history do not disclose hidden session IDs to other owners. Board tasks and stamped messages only elect sessions with the required protocol.

If nobody is live, the hub holds an accepted person item for the first eligible session that registers or returns via `hello`. If all live sessions are new and unpinned and there is no live thread origin, the item waits for real input or a pin. The home workspace is only a spawn location, never a person delivery preference. If that session leaves before reading, another session can take it. An offer is reserved for one minute while the session remains live. Changing activity or pins does not move an active reservation; closure or lease expiry lets another session take it. V7 acknowledgement is fenced by the reservation generation, including reservations made before rollout. Acknowledgement removes the item from the pending inbox. Each recipient may have up to 100 pending person items or 64 MiB of pending content including attachments; sends over either limit return `rate_limited`. Unacknowledged items age out after 14 days, separately from normal expiry. If a normal deadline elapsed during the hold, the first delivery response includes the renewed deadline based on the original TTL. After normal expiry, only the recipient can download a chat DM attachment while the DM is still undelivered. Legacy clients that do not opt into offline DMs can still receive an explicit `no_active_session` response, not a silently dropped item.

**Inbox `from_self` and `wake`.** `from_self: true` on a message indicates that the hub identified the sender as the receiving session’s owner. For a person-addressed message from that owner, the hub adds `wake: false` when delivery is not to the originating session of the thread. Show the report without starting a turn. The field is never accepted from callers. Thread-origin deliveries, explicit session deliveries, human prompts (`direct_human` or `human_prompt`), requests/asks, and messages from other owners have no `wake` field and keep their normal behavior.

**Automatic open is an offline fallback for pending requests.** When any recipient agent session is live, even in another project, the hub does not queue an automatic open. Otherwise the app may start a session in the request's project or home under the existing device preferences. That session receives held items if it is the first to say hello; a session opened manually in the meantime can take them first.

- It is a **new** kind, `inbox_open`, with `"v": 2`. The operator command `open` (`start_session`, with `cwd`) stays as it is.
- **Old path, until cutover.** For a desktop that does not advertise `inbox_open_v2`, the hub keeps the current automatic spawn, which sends `open` with `cwd` and uses `MEGAMIND_INBOX_HOME`. The old path and the env are deleted only at the T5.3 cutover of that hub.
- A v1 consumer never gets `inbox_open`, because:
  - desktop hello gets a bounded `features: string[]` field (at most 16 entries of 32 chars), stored on the live desktop presence;
  - the hub queues `inbox_open` only for a desktop that advertises `inbox_open_v2`;
  - `GET /device/commands` returns `inbox_open` only to a device whose live presence advertises it, which checks again at delivery.
- The work is in four places. The app poller (`device-command-poller.ts`) and the executor accept the new kind. On the hub, the session-link step and `omniSpawnBind`, which is the enqueue hook, handle it too.

```json
{ "v": 2, "harness": "pi", "target": "project:site", "title": "Megamind: …", "inbox_item": "…" }
{ "v": 2, "harness": "pi", "target": "home",         "title": "…",           "inbox_item": "…" }
```

**Rules.**
- There is no `cwd` and no `prompt`.
- The app resolves `target` only through its local map for that account and company.
- It canonicalizes the path, and refuses network paths, other-OS paths, a path outside the workspace that it resolved, and a folder that belongs to another company.

**Gate** (rechecked when the command is queued):
- `auto_open=projects`: only `project:*`;
- `all`: also `home`, but only if `home_set`;
- `off`: never.

**Dedup key.** It is `(recipient, device, inbox_item, target)`, with `target` exactly `project:<id>` or `home`.
- One in flight: while an `inbox_open` for the same (recipient, target) is queued, running or settling, the hub queues no new one. Each new item stays pending until a recipient session comes online.
- Settle time: 3 min.
- After a failure, that (device, target) waits 1 h. Other devices are not blocked.
- A failed or unsupported spawn never consumes the inbox item.
- **Command → session link.** The spawned Pi sends `spawn_command=<command id>` in its first hello. The hub binds the command to that session. Inbox delivery follows the person rules above; the command does not reserve items ahead of another hello.

**Result errors.**
- `project_not_mapped`: 1 h backoff for (device, target).
- `home_not_set`: the hub sets `home_set=false` for that device.
- `workspace_profile_mismatch`
- `path_rejected`

### 8.1 One capability model for every client (additive, 2026-12-03)

The App, the Agent and an OAuth connector use the same tools. Nothing is client-specific.

**Owner grant.** An operator grant with `scopes: ["owner"]` carries every operator scope (`open`, `close`, `speak`, `read_inbox`, `attach`): the owner's own permissions. `start_session` with a `prompt` is allowed under it. An OAuth client without a grant from the session's owner is still refused (`forbidden`), and a grant never reaches another person's sessions or devices.

**Control sender.** A `control` item (read.schema.json `#/$defs/control`) now carries `from_via: "oauth"` and `from_owner_id: <actor>`. The hub queues a control only for the session owner's granted client, so a client that sees a control without these fields treats it as the owner's. A client must read controls even while model-visible intake is pending.

**Owner messages.** The hub emits `from_self: true` when the authenticated author's account ID equals the recipient session's owner ID. The device, OAuth client, or originating session need not match. The field is omitted (never `false`) for a different or unknown author and for system-generated updates. It is output-only; client input cannot set it. The Agent treats `from_self === true` as owner input: a busy Agent steers the running turn, and an idle Agent starts a turn. Other senders wait for the turn to end.

This applies to session inbox deliveries (including v7 intake, v8 inbox and messages queued by `steer_session`). In v8 `read_session` history the comparison is with the owner of the session being read, not the viewer; in `wait_for` request outcomes it is with the polling account. `from_owner_id` and `from_via` keep their existing body-provenance meaning. For a request update, `from_self` identifies the authenticated author of the transition, not the author of the original ask or any retained result. The legacy `reply_request` item mixes the original body and the result, so it does not attest either as the update author's body. A normalized `reply_request` attests an unambiguous reply body only; a status change cannot re-attest older text.

**Open by project.**
- `start_session` takes exactly one of `cwd` (absolute) or `project_id`. Two or none is `invalid_request`.
- With `project_id`, the hub picks the caller's live desktop that advertises the desktop feature `operator_open_project` and lists the project in `mapped_projects`. An explicit `device` must meet the same condition. If no such desktop is online but another of the caller's desktops is, the error is `invalid_request` with `detail.reason = "project_not_mapped"`; otherwise `forbidden`.
- The command args keep `project_id`; the hub stores no path. The desktop (mm) resolves the project through its own map, refuses a folder that belongs to another company (`path_rejected`) or a missing mapping (`project_not_mapped`), and hands the App or the headless launcher a plain `cwd`. The auto-open prefs (§7) gate only inbox items, not the owner's open.
- A desktop without the feature (App 2.0.114 and older) never gets a `project_id` open; `cwd` opens work as before.

**Mapped projects.** Desktop `hello` takes `mapped_projects: string[]` (at most 256 ids, §1 project id format; only with `harness: "desktop"`). It lists the project ids that the device maps to local folders for this company, never the folders. Omission on a hello clears it, like `features`. mm sends it with every presence hello and at once after a map change.

**Listings.**
- `list_projects` items gain `devices: [{id, label, open}]`: the caller's own online desktops that map the project; `open` says whether that desktop accepts `start_session` by `project_id`. Other people's devices are never listed.
- `list_sessions {project_id}` lists the Agents in a project with `device_id`, `device_label`, `get_status`, `status_since`, `last_seen`, and now `last_input_at` (last human input, or `null`).

### 8.2 MCP v8 surface (additive, 2026-12-04; superseded)

> Superseded by the one tool tree in `contract/mcp-tools.json` (2026-12-19).
> The section below is history; tool names in it were updated to the current
> ones where they map one to one.

Everything here is additive. A client pinned to protocol `2025-03-26` (App 2.0.114, Agent <= 0.6.12, an older connector) sees the same `tools/list`, the same response shapes for every legacy name and the same error codes.

**Protocol.** The gateway serves `2026-07-28`, `2025-11-25`, `2025-06-18` and `2025-03-26`.
- `MCP-Protocol-Version` may carry any of them; another value is HTTP 400 `invalid_request`, as before.
- `initialize` answers the requested revision when it is `2025-03-26`, `2025-06-18` or `2025-11-25`; any other request gets `2025-03-26`.
- `server/discover` returns `{resultType: "complete", supportedVersions, capabilities, ttlMs, cacheScope: "private", _meta: {"io.modelcontextprotocol/serverInfo"}}`.
- A request whose `params._meta["io.modelcontextprotocol/protocolVersion"]` names another revision gets JSON-RPC `-32022` with `data: {supported, requested}`. Results of a `2026-07-28` request carry `resultType: "complete"` and `_meta["io.modelcontextprotocol/serverInfo"]`.
- `tools/call` params accept `_meta`.
- `initialize.capabilities.<slug>` gains the flag `surface_v8: true`; `core` stays `6`.

**Which listing.** (Superseded.) Every request now gets one listing: the company subset of `contract/mcp-tools.json`, filtered per caller; old tool names are accepted on `tools/call` through the hub's alias table and counted in `/api/health`. The v6/v8 listings, `MEGAMIND_MCP_SURFACE` and `X-Megamind-Surface` are gone.

**Shared names.** A call to `send_message`, `reply_request`, `post_note` or `read_inbox` that validates as the legacy tool takes the legacy path and returns the legacy shape. Otherwise it is the v8 tool: `session_id` and `request_id` are optional, and `read_inbox` reads like `read_inbox`.

**Implicit caller session.** A v8 call without `session_id` acts through the device's implicit session, a deterministic UUID per device stored as `mm_agents` with `harness: "mcp"`. It is never included in the session lists of `list_sessions`, `list_sessions`, `list_sessions` or `get_status`, never matched by a ref or label, and never chosen by inbox routing. A v8 write without `request_id` derives one from device, tool, arguments and the current minute, so a retry inside that minute is idempotent.

**Caller identity.** `get_status` with scope `me` reports `me.session_id` (full UUID) and `me.session` (short ref) for a caller bound to a session. Pass `session_id` to identify a session on the calling credential, including a hidden Personal pane. Without it, `get_status` uses the credential's existing open implicit session, or its sole live `hello` session. If neither identifies the caller, both fields are omitted; `get_status` does not create a session. `steer_session` also accepts an optional `session_id` for the sending pane; `session` still names the target. A hidden sending pane's session and device IDs are not included in the delivery.

**Results on the v8 wire** (`2025-06-18` or newer, or opt-in):
- A v8 tool, or a shared name whose call did not validate as the legacy tool, returns `structuredContent` (the JSON payload) and one concise text block. A call that took the legacy path keeps the legacy JSON text and legacy codes on every revision. `response_format: "detailed"` makes the text the full JSON. Text is capped at about 6,000 tokens and ends with a line naming the argument to narrow.
- A request on `2025-03-26` that calls a v8 tool gets the JSON payload as text, as for every legacy tool.

**Errors.** On the v8 wire a tool error is `{error: {code, message, field?, expected?, hint?, candidates?, detail?}}`.
- The v8 codes are `not_your_session`, `unknown_session`, `no_desktop_online`, `harness_unsupported`, `scope_missing`, `area_claimed` and `claim_stale`.
- On the `2025-03-26` wire, a pure v8 tool keeps its code and moves `field`, `expected`, `hint` and `candidates` into `detail`. A legacy name maps the v8 codes back to `forbidden` (`area_claimed` and `claim_stale` map to `conflict`), so `error.schema.json`'s closed code list still holds for legacy names. Its argument failures gain `detail: {field, expected, hint}`.
- An unknown tool stays a JSON-RPC `-32602` ("Tool not allowed") with `data: {code: "unknown_tool", hint, candidates}`.
- Hub messages are English.

**One permission rule (`omniCan`).** Session control (`open`, `close`, `speak`, `read_inbox` transcript, `attach`) is decided the same way for every client:
- a `readonly` role never controls;
- the target session must belong to the caller (`not_your_session` otherwise). With `OWNERS_READ_SESSIONS=1` an owner of the company may also read the transcript of another owner's session, unless it is hidden or in a project private to one person. The control item then carries the reader in `from_owner_id`, and who stops being an owner no longer reads what they asked for;
- an OAuth client acts only within its operator grant (`scope_missing`);
- a device credential acts as its owner unless `mm_devices.operator_off` is set. The owner sets it from a browser login with `PUT /devices/{id}/operator {"enabled": false}`, which answers `{id, operator}`. A device credential cannot call that route, and another person's device id is `not_found`.

This applies to the legacy names too: a device credential can now call `start_session`, `stop_session`, `read_session`, `wait_for` and `attachment_upload` for its owner's own sessions. The legacy listing still shows them only to a granted connector. A `control` item queued by a device credential carries `from_via: "device"` (read.schema.json `#/$defs/control` now allows `oauth` or `device`). Agents <= 0.6.12 honor only `oauth` controls; a device-queued close still closes the presence, and the transcript of such an Agent times out. Every v8 control or coordination call (`start_session`, `steer_session`, `stop_session`, `read_session view=transcript`, `delegate_task`, `post_note` with `to` or `close_me`, `task` writes) is written to `mm_operator_audit`, for device credentials as for connectors.

**Addresses.** A session is a full UUID, a hex prefix of at least 6 characters (`ref` is the first 8), or a label. `delegate_task` and `post_note` also take `project:<id>`: the caller's live session in that project, or the caller's inbox for the project. A miss returns `candidates`: the nearest `#channel`, `@handle` and session labels the caller can see.

**Starting a session in another project.** Use `start_session {project_id, prompt?, worktree?, origin_session_id?, session_id?, harness?, device?, title?, wait_s?, request_id?}`. The existing absolute `cwd` form is still accepted instead of `project_id`, but not with `worktree`. `harness` defaults to `pi`.

- `worktree` is `true` or `{branch?, base?}`; omit it to open the mapped folder itself. A worktree is always a fresh branch, named `megamind/<command_id>` by default, based on `HEAD` unless `base` names an existing ref or commit. Both names use a conservative Git ref subset: 1–255 ASCII letters, digits, `.`, `_`, `-`, and `/`, beginning with a letter or digit, no `..`, and no empty, dot-prefixed, dot-terminated, or `.lock`-terminated slash component. `HEAD` is not a branch name. No caller-supplied worktree path, Git options, or revision expressions are accepted.
- `origin_session_id` is a lowercase UUID of one of the caller's sessions. `origin_session` is an alias for older Agents; if both names are supplied, their values must match or the tool returns `invalid_request`. An explicit UUID outside the caller's own sessions is `forbidden`. It defaults to the caller's registered `session_id` on that credential, including a hidden Personal-pane session supplied by the runtime, or the credential's implicit MCP session if neither field is sent. The hub queues `kind: "open"` with args `{harness, project_id, prompt?, title?, worktree?, origin_session_id?}` (or `cwd` replacing `project_id` for the existing absolute-folder form). The hub retains the origin for linking, but sends it in command args only to a desktop advertising `operator_open_origin`. A mapped desktop without `operator_open_worktree` cannot take a worktree open (`unsupported_feature`). Routing (`device`) and waiting (`wait_s`) are hub-only.
- mm creates the worktree locally under the mapped repository root and uses the resulting `cwd` for the App tab or the headless Agent. The App gets its existing open args with `cwd`; neither it nor the Agent creates a worktree. Both launch paths get `MEGAMIND_OPEN_COMMAND_ID=<command id>`, and an origin-capable mm also passes `MEGAMIND_ORIGIN_SESSION=<origin UUID>` (see [client-daemon](client-daemon.md)).
- The new session sends `hello {…, open_command_id}`. The hub binds the command to it and keeps the origin on that link. `hello.session` and the owner's session items in `get_status`, `read_session`, and command wait results carry optional `origin_session_id` (the full origin UUID).
- **The task.** With a `prompt`, when the computer announces the desktop feature `session_results_v1`, `start_session` also returns `task_id`: an ask of its own, already delivered (the prompt goes with the command, which carries `task_id` beside `args`). `wait_for` takes it before the session exists. The hello with `open_command_id` binds it to the session, and only that session reports on it. The answer reaches the opener's inbox as a `reply`, and `wait_for`, `get_status` (`delegations`) and the event `request.updated` say `ended_by`:

  | `ended_by` | `state` | when |
  |---|---|---|
  | `reported` | `done`, `failed` | the session called `reply_request`; final |
  | `turn_ended`, `error` | `in_progress` | it stopped, or its turn failed, without a report; `wait_for` returns, the task stays open. A message to the session, or its next turn, clears it |
  | `closed`, `crashed` | `failed` | it is gone. A late report of it still counts. After a day without a sign of its computer the server says `closed` |
  | `never_started` | `failed` | the command failed, or no session said hello in its 10 minutes |

  `interrupted` and `excerpt` are `true` when they apply, and `note` says it in a sentence. The opener is not told of a close it asked for, or that follows a last message it has read. `/me/requests` (inbox) and `asks_for_me` leave these tasks out: they are the session's, not the person's. Its prompt and its answers are the owner's alone, like a transcript: a colleague does not see them in the sessions' history, and its report makes no handoff.
- `start_session` returns `{command_id, await_id, state}`; `await_id` is the same id. Omitting `wait_s` waits up to 10 seconds (within Agent v0.6.16's 15-second request timeout); `wait_s: 0` returns immediately and the maximum is 50 seconds. The hold ends when the child links or the open fails. Reuse the same `request_id` UUID to retrieve the original command instead of opening a second session. With no key, the hub deduplicates identical launch arguments on the same credential for one minute; changing `wait_s` alone does not create a new launch. A linked result has `state: "started"` and `session: {session_id, ...}` with the full child UUID. A failed open reports `state: "failed"` and an `error` code if available. If the wait ends before linkage, use `await_id` to continue waiting. `await.ready[]` for a linked open keeps `session` (ref) and `session_id` (UUID) and adds `session_item` with the new session, including its `origin_session_id`. Both start and await text show the full child UUID.

**Steering.** `steer_session {session, input, mode?: "queue" | "interrupt"}` defaults to `queue`. The delivered `kind: "message"` item adds `steer: {mode}`. This records the sender’s requested mode; it does not change scheduling on older Agents. The returned message `id` can be used with `wait_for` only by the sending account on the credential that sent it. Before acknowledgement it is listed in `pending` and in `pending_steers` as `{id, kind: "steer", state: "delivered"}`. Once the target acknowledges it, `ready` contains `{id, kind: "steer", state: "read"}`.

**Waiting.** `wait_for {ids?, inbox?, since?, timeout_s?}` holds one POST (default 25 seconds, max 50) until an ID is ready or a new pending item is visible in the caller’s inbox. An `open` is ready when linked or failed; a steer is ready when acknowledged. With `inbox: true`, only items with an inbox timestamp strictly after the call or an explicit RFC3339 `since` can wake the call. The `read_inbox` cursor acknowledges a delivery and is not an `wait_for` cursor. `wait_for` does not deliver or acknowledge anything. It returns `{ready, pending, pending_steers?, inbox?, inbox_new?}`. When `inbox: true`, `read_inbox` is the existing account-wide unread message count for information, and `inbox_new` indicates whether new pending items were found for the calling session. `delegate_task`, `start_session` and `read_session` take `wait_s` for the same purpose. A held call counts as one request against the per-device rate limit. No write transaction is held while waiting. The hub checks about 25 ms after a relevant write, at most once per 250 ms per waiter while writes continue, and every 5 seconds without one. It allows four concurrent holds per device and 256 per hub process; over the limit, the call returns the current state with a `hint` rather than holding.

**Status.** Every `get_status` scope includes `company` (the hub’s configured display name, or its tenant name by default), rendered as `Company: ARCA` for ARCA.

**Board (`mm_board`) and claims (`mm_claims`).**
- Board entries have kind `claim`, `decision`, `blocker`, `done` or `note`. `claim` entries are written by the hub. `task op=note` posts `decision`, `blocker` or `note`. `task op=done` posts `done` and releases the task's claims. The board is read with `task op=board` or `status scope=project` (the last 20 entries).
- `task op=claim {areas, mode: exclusive|shared, task, takeover?}`. An area is a repo-relative directory prefix (`server/`), a file, a glob (`*` within a segment, `**` across segments, `?`) or `path#symbol`. Overlap is prefix and glob aware, and a path claim overlaps every symbol claim inside it. The check and the insert run in one transaction.
- An overlapping live exclusive claim, on either side, refuses the call with `area_claimed`. `candidates` name each holder, its mode, task and last heartbeat. Shared claims coexist, and the answer lists `overlaps`.
- In both cases each holder gets an inbox message from the claiming session, starting `[megamind] overlap in <project>`. Both sides' devices get the events stream event `overlap`, and board writes emit `board` with the post's id and project. Clients that do not know these event kinds just poll.
- A claim whose session has not heartbeat for 10 minutes, or has closed, is `stale`: an overlapping claim is refused with `claim_stale` until it passes `takeover: true`.
- `hello`/`hello` `overlaps` keep their shape and now match by prefix and glob.

## 9. Projects and ops

### 9.1 Projects

```sql
mm_projects(id PK, name, hidden, source, added_by, created, legacy_meta JSON)
mm_project_repos(project, github_repo_id UNIQUE NULL, repo_url, PRIMARY KEY(project, repo_url))
```

- **Seed.** A catalog file (`PROJECTS_FILE`, `PROJECTS_URL`) fills a new company once. After that the projects are its own.
- **GitHub source.** The organization connected on the company page. The server fetches an installation token when the company needs one and keeps it in memory. A company can instead have a GitHub App of its own in the environment (`GITHUB_APP_ID`, `GITHUB_INSTALLATION_ID`, `GITHUB_ORG`, `GITHUB_WEBHOOK_SECRET`, `GITHUB_PRIVATE_KEY_FILE`) with its HMAC-authenticated `POST /github/webhook`; the webhook must match the installation id and org.
- **Inventory.** A GitHub webhook or a change of the connection runs the same full, paginated inventory as the one-minute fallback. Matching by GitHub repo id keeps project ids stable through renames. Repos lost from the installation are hidden, not deleted. A manual hide stays across syncs. Inventory does not modify manual projects, even if their repositories later become visible to the installation.
- **Status and errors.** Authenticated `GET /projects/status` returns `200 {status:"ok"}` when a credential is configured and not locally expired. They return `409 {error:{code,message}}` with `github_not_connected` when no applicable connection exists or `github_token_expired` when the configured installation token is missing or expired. In either case inventory leaves the catalog unchanged. A mismatched org returns `409 github_org_mismatch` in the same envelope.
- **Adding a repo.** `POST /projects {repo_url}` (active member) accepts `https://github.com/<owner>/<name>` and returns `200 {id}`. If visible to the installation it is a `github` project; otherwise (or without an installation) it is `manual`. The hub does not verify that a manual repo exists. If a connected org's token has expired, adding a repo in that org returns `github_token_expired` rather than guessing its source. The normalized `host/owner/name` key cannot be added again, including for a hidden project (`409 conflict`). Installation credentials are never sent to another host.
- **Listing.** The `list_projects` MCP tool and `GET /projects?limit=&cursor=` both return `{items,next_cursor}`. Items add `source: "github"|"manual"` and `repo_keys: ["host/owner/name"]` alongside the existing `repos` field. Legacy catalog entries use `"github"`.
- **Hiding and deleting.** `PUT /projects/<id>/hidden {hidden}` stops new auto-open but retains the project. `DELETE /projects/<id>` requires an active owner/admin and returns `200 {ok:true}`. An installation-visible GitHub repo can be rediscovered by inventory; use hide for a persistent override.
- **Id of a new project.**
  - It is the repo name in lowercase, normalized to the §1 format:
    - every character outside `[a-z0-9-]` becomes `-`;
    - runs of `-` collapse to one;
    - leading and trailing `-` are removed;
    - an empty result becomes `repo`;
    - the result is cut to 48 characters, which leaves room for suffixes.
  - For example, `.github` becomes `github`.
  - On a clash, the hub adds `-<owner>`, then `-2`, `-3` and so on.
  - After creation the id never changes, even when the repo is renamed or moved.

### 9.2 Ops

**Machines.** The operator of the server lists the machines of each company, with their host keys and signer files, in `MEGAMIND_VMS_JSON`. No company can add or change one. The commands run in the server's process (`server/internal/remote`), asked for by a personal agent.

**`GET /api/<slug>/ops`** (members) returns `{ vms: [{id, label}], manual: "<markdown>" }`.
- `vms` lists the machines of this company.
- `PUT /api/<slug>/ops/manual` is open to any creator.

- **Audit.** Each `vm_exec` writes a start record before it runs and a finish record after, in the company's append-only audit: who, company, target, full command, start and end time and exit code (null when SSH did not report one). If the start cannot be written, nothing runs. The company-facing activity feed exposes only the redacted preview and HMAC.
- **Admission.** Each command registers itself, and only then checks that the connection is alive, reaches the company and has the machines box, and that the person is an active operator. A removal, or the end of the connection, cancels what is registered. So nothing slips between the two.
- **Operators.** With `VM_MEMBERS=1` on the company, all active members are operators of its machines (D5). Without it, `MEGAMIND_VM_OPERATORS_JSON` is the allowlist, by e-mail. It is never read as a denylist.
- **Residual risk (D5).** A member can run arbitrary commands through `sudo`, including persistent changes, reading any secret on the company VM, and disabling local controls. Cancellation does not reverse changes. Do not share a root-accessible VM or its credentials across tenants or run the server on those targets. Append-only SQLite triggers prevent ordinary application edits, not tampering by an administrator of the audit host. Full commands can contain secrets; restrict database and backup access, and keep secrets out of command arguments. An unmatched start indicates an unknown outcome, not success or failure.
- **Ops skill.** The Agent builds `<slug>-ops` from `GET /ops`. It uses `vm_exec` only.
- **Direct SSH migration** (it must finish before §11 can claim the removal time for VMs):
  1. Make a list of the direct SSH paths: `ssh-provision.ts:126-169` and `megamind-owners-sync.sh:264-271`.
  2. Stop new provisioning.
  3. Remove the managed `authorized_keys` entries from the company VMs.
  4. Until step 3 is done, a removal also runs owners-sync. The removal time for direct SSH is "at the next owners-sync", and it is shown that way.
  5. After cutover, owners-sync takes its keys from the directory members, not from GitHub.
- **Direct SSH sessions.** Direct SSH sessions that are already open are outside the removal guarantee until step 3 is done.
- **Limit.** A process that already runs detached on a VM (for example `nohup`) is outside the removal guarantee. The ops manual must say so.

## 10. Optional features

`GET /api/<slug>/health` and the MCP `initialize.capabilities.<slug>.features`
list the features. Two are off until the operator turns them on: `ops_v1`
(§9.2, `OPS_V1=1`) and Space sessions (`SPACE_SESSIONS=1`).

A route whose feature is off answers `501 {"error":{"code":"feature_disabled","message":…, "detail":{"feature":"<feature>","flag":"MEGAMIND_<FLAG>"}}}`, never a bare 404. Clients show the route, status, code and flag.

## 11. Personas (acceptance)

| Persona | Companies | Must be true |
|---|---|---|
| P1 Gabriel | arca, omni, lumen | He has a switcher with 3 companies, and items reach him in each one. |
| P2 | omni | He has no switcher. A Windows base folder works. He can deploy on Omni VMs. |
| P3 | arca | He can deploy on ARCA VMs. Omni is invisible to him. Removal ends company, agent and live-stream access in under 10 s, and direct SSH as §9.2 says. |
| P4 | none | `/me/companies` returns `[]`. The Agent is personal-only and makes no hub call. |

**Cross cases:**
- P1 → P3 in arca: an Agent opens in P3's mapped folder and replies.
- P3 → P2: `not_found`.
- P1 invites P4 to lumen: Lumen appears in P4's app with no reinstall.
- P3 is removed and then invited again: none of P3's old devices work.
