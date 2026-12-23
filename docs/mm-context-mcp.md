# §9 V1 — contract between mm (site-resend-api) and its clients (Agent/megamind-read-capability)

Status: AGREED 2026-12-05 (megamind-read-capability draft, decisions by site-resend-api below). Supersedes docs/mm-local-v1.md.
Requirements: Mac and Windows; loopback 127.0.0.1 plus the token in api.json, with no Unix socket (§12); prompt cache preserved (§9.2).

## 0. Transport and auth (one door)
- mm already publishes `<root>/mm/api.json` `{url:"http://127.0.0.1:<port>", token, pid, version}`, where `<root>` is `MEGAMIND_HOME` or `~/.config/megamind` (or `%USERPROFILE%\.config\megamind`).
- **`mm mcp` over HTTP:** `POST {url}/mcp`, MCP Streamable HTTP with the same bearer and the same guard as the local API (exact Host, no Origin). Every holder of the daemon bearer is one trusted principal (the same OS user). HTTP clients are not isolated from one another, and a session UUID is not a credential. This endpoint returns JSON (no GET/SSE stream or `Mcp-Session-Id`); notifications return `202` with no body. It supports protocol versions `2025-06-18` and `2025-03-26`.
- **`mm mcp` over stdio:** running the `mm mcp` command gives a stdio MCP server that proxies to the daemon (and starts the daemon if needed). This is for clients that only speak stdio, or that should never see the token.
- Pi uses HTTP directly. Claude Code, Codex, Gemini CLI and Antigravity use stdio through `mm setup`.
- `GET {url}/v1/status` gains `features:["sessions_v1","context_v1","local_messages_v1","mcp_v1","hub_proxy_v1"]`. The Agent turns each part on by feature, so an older mm keeps working the way it does today.

## 1. Session identity (shared by context, presence and mcp)
A client opens its session once and sends heartbeats every 30 s and whenever busy/idle changes. Opening is idempotent per client UUID. mm also sweeps sessions whose PID has died. See the wire table below.

mm resolves the company and project from the cwd (§8 map). An unmapped cwd starts local only. The first hub tool for a company registers the session there without a project; later heartbeats and close mirror to every registered company. A failed hello returns the hub error instead of forwarding the tool. If the outcome is uncertain (for example, the reply is lost), mm retries hello before the next tool call and still sends bye on close or account switch. During the Pi transition, the Agent uses `hub_presence:"self"` while it owns hello and intake; mm lists the session without mirroring it. When the Agent hands hub traffic over to mm, it uses `hub_presence:"mm"` (the default). A session is bound to the active account and to the enrolled company credential generations present at open. Logout and account switch close all sessions and send bye to their previous hubs before revocation. Credential replacement closes sessions mapped or registered to that company; other sessions cannot use the changed credential until reopened. Stdio assigns the session ID per connection, uses `"mm"`, and closes it on EOF; `_meta.megamind.session_id` stays optional.

## 2. `mm context` (two layers, a single source)
### Layer 1: static (system prompt)
- **Endpoint:** `GET /v1/sessions/{id}/context/static` → `{hash, text}`. The same payload comes back in the open response.
- **Text:** at most ~1 500 tokens, plain text built by mm, in English except data. It holds:
  - identity and origin: session_id, company, project, origin_session_id and open command, report language (pt-BR);
  - the map: for each company, mapped projects → folder, plus projects not yet cloned;
  - company infrastructure and rules: authorized SSH aliases, environments, approval rules.
- **Fixed for the session.** The Agent places it in the system prompt once, at the first turn, and NEVER replaces it during that session, even if mm's hash changes. The new hash is picked up by a new session or /reload.
- **Determinism:** the same inputs produce the same bytes, with stable order, no timestamps and no counters.

### Layer 2: delta (per turn, only when something changed)
- **Endpoint:** `GET /v1/sessions/{id}/context/delta?since=<hash>` → `204` if nothing changed, or `200 {hash, text}`.
- **Text:** at most 800 characters (~200 tokens), enforced by mm. mm truncates by priority and emits no timestamps; the client also truncates any overrun and logs it. It holds:
  - presence: other live sessions in the same repo or worktree, as a collision alert, with the busy note;
  - git state: branch, dirty, ahead/behind, and the test command if mm knows it;
  - counts and titles: up to 3 pending inbox items and the board tasks of this project;
  - the handoff packet from start_session (repeated until a request sends `since` equal to one of the last 16 distinct hashes emitted with the handoff).
- **Pi:** in `before_agent_start` it calls delta with the last hash. If it changed, it attaches a custom message (`megamind-context`, not shown in the TUI) to the turn, after the user's input. The system prompt is never touched.
- **Never mutable state in the system prompt.** Today the Agent's `<megamind_harness>` block carries the session/project/presence. It will be frozen at the first turn and then replaced by Layer 1.

## 3. `mm mcp`: tools (one server for every company)
- **One catalog:** `contract/mcp-tools.json`, shared with the server, which also serves it to personal agents. Read: `get_status`, `list_sessions`, `read_session`, `read_inbox`, `wait_for`, `search_workspace`, `list_projects`, `read_board`. Write: `send_message`, `reply_request`, `delegate_task`, `start_session`, `steer_session`, `stop_session`, `claim_area`, `release_area`, `post_note`. With Spaces on: `list_spaces`, `read_space`, `set_space_work`.
- **Local first:** with no company connected mm lists and serves the local subset (`get_status`, `list_sessions`, `read_session`, `read_inbox`, `wait_for`, `send_message`, `start_session`, `steer_session`, `stop_session`). A session id, 6+ hex prefix or label of this computer routes locally; anything else goes to the company. Company tools appear when a connected hub lists them for this device (role, grants, features).
- **Company routing:** `company` (only on `send_message` and `delegate_task`, only with two or more companies) picks one; otherwise the session's company, else every connected company (reads answer per company, writes to a session try each until one knows it).
- **Projects for people:** an item for `@person` belongs to a project (strict addressing is the hub's only routing): the session's own, or `project` on `send_message` and `delegate_task` (a project id, or `home`) when the session has none.
- **Older clients:** mm keeps ONE alias table of the names it served before (`node/internal/mcp/aliases.go`, mirroring the hub's). Old names are never listed; their hits per name are in `mm status --json` → `mcp_aliases`, and an entry with zero hits for 30 days is deleted. An unbound `/mcp` (no `?session=`, the Agent extension before its update) lists the current tools with a `session_id` argument and takes the session from it.
- **Session binding:** no tool takes a session id. stdio binds the session it opens; HTTP binds with `POST /mcp?session=<uuid>`. An unbound call gets one `session_unbound` error that says how to bind. mm sends the session to hubs in `_meta["megamind/session_id"]`.
- **Narrowing:** `?read_only=true`, `?toolsets=read,write,sessions,board,spaces` (stdio: `--read-only`, `--toolsets`, `MEGAMIND_MCP_READ_ONLY`, `MEGAMIND_MCP_TOOLSETS`).
- **Answers:** arguments are checked against the listed schema before any local or hub call; answers drop empties and internal fields and stop at 16k characters (`max_chars` on `read_session` raises it) with a note.
- **Inbox:** `read_inbox` merges this computer's inbox and each company's; its cursor (one for all) marks the page it came with delivered.
- **Onboarding** is CLI only (`mm onboard`); context is delivered by `mm deliver`/`mm context` hooks, not tools.

## 4. Local presence, replacing `peers`
Local messages never pass through the hub. Send reports `delivered` if the receiver has an inbox long-poll waiting, otherwise `queued`. A cursor skips the prefix without acknowledging it; the explicit ack commits delivery. Unacknowledged messages replay with the same IDs if the same live client process reopens after a daemon crash; acknowledged messages do not replay. Close and the dead-PID sweep delete the inbox and cursor. Startup garbage collection removes orphaned inbox files. Clients use message IDs to deduplicate processing if they crash before their ack commits. mm allows at most four waiting inbox polls per session and 256 per daemon.

Accounts: two local sessions have the same owner when they are bound to the same account (the active account when each opened; two sessions with no account count as the same owner). Between different owners mm refuses `steer` (queue or interrupt), `stop_session` and `local_transcript`/`read_session` transcripts with `403 not_your_session` and queues nothing. A message to an ended session of another account is refused the same way: mm never opens a session in its folder and never picks an heir there; heirs are only sessions of the ended session's account. mm's MCP resolves a label or 6+ hex prefix only among the caller's account's sessions (`GET /v1/local/sessions?from_session_id=` marks the others `other_account`), anything else goes to the hub as before; a full session id still reaches any live local session. A plain message to a live session of another account is delivered (inboxes are open until per-session inboxes, `session_inbox_v1`), labelled `[agent, this computer, another account's session]` and carrying `other_account: true`.

Clients publish the latest transcript after a settled turn, only when it changes, and redact secrets before publishing. The daemon keeps one snapshot per live session. A read uses this snapshot immediately, including an empty snapshot. Only a target that has never published receives a control request; it has 10 s to answer.

After local parity is proven in the Agent (two Pi sessions and one Claude Code session over mm MCP), the Pi `peers_*` tools become aliases for `local_*` for one release, then are removed.

## 5. `mm setup` (one login, every client)
`mm setup [--client all|claude-code|codex|gemini|antigravity|pi] [--dry-run]`. It is idempotent and replaces only the `megamind` entry. It backs up a changed existing file as `<file>.megamind-bak-<UTC yyyymmddThhmmssZ>` before atomically replacing it, preserves the existing mode, and leaves unreadable or invalid configs untouched with an error. `--dry-run` previews only the proposed entry changes without writing or backing up. Setup checks the original file size, modification time, and SHA-256 just before renaming; on a conflict it aborts and removes the backup it made. JSON edits splice only the managed entry or missing key. Codex drops comments between replaced Megamind settings and preserves the comments, blank lines, and line endings leading into the next table. Close the clients before applying: they rewrite these files while running. `--client pi` checks `api.json` and the running daemon status without starting a daemon.

| Client | File (Mac / Windows) | Entry |
|---|---|---|
| Claude Code | `~/.claude.json` → `mcpServers.megamind` (user scope) | `{type:"stdio", command:"<abs mm>", args:["mcp","--harness","claude-code"], env:{}}` |
| Codex | `${CODEX_HOME:-~/.codex}/config.toml` → `[mcp_servers.megamind]` | `command="<abs mm>"`, `args=["mcp","--harness","codex"]`, `env_vars=["HOME","USERPROFILE","MEGAMIND_HOME"]` |
| Gemini CLI | `~/.gemini/settings.json` → `mcpServers.megamind` | `{command, args:["mcp","--harness","gemini"]}` |
| Antigravity | `~/.gemini/antigravity/mcp_config.json` → `mcpServers.megamind` | `{command, args:["mcp","--harness","antigravity"]}` |
| Pi (Agent) | no MCP config. The Agent finds mm through api.json and turns `mcp_v1` on | n/a |

- **Entries that already exist on Gabriel's Mac (checked 2026-12-05):**
  - Claude Code (`~/.claude.json`) and Codex (`config.toml`) already have a server called `megamind`, pointing at the legacy per-company server `node ~/ARCA/arca/bin/megamind-mcp.mjs --harness <x>`. In Codex it also carries `env_vars` with the legacy tokens.
  - `mm setup` REPLACES that `megamind` entry. It is ours, not the user's. The tool backs it up and reports what it replaced.
  - The new Codex entry carries `env_vars = ["HOME","USERPROFILE","MEGAMIND_HOME"]` and no legacy token.
  - Gemini has no `mcpServers` yet. Antigravity has an empty `mcp_config.json`, which is treated as `{}`.
- **One client session per stdio process:** each client starts one `mm mcp` per session. That process opens the session in §1 at startup with `harness` from `--harness <client>` (default `gemini`), the process cwd and the parent's pid, and closes it on EOF. So the args are `["mcp","--harness","<client>"]`.
- **Who owns what:** megamind-read-capability writes the per-client table and the validation (paths confirmed against each client's current docs, plus a fixture test for each). site-resend-api ships it inside the `mm` binary.
- **Optional context for stdio clients:** a hook or instructions file that calls `mm context` at session start (Claude Code `SessionStart` hook; for the others, an `AGENTS.md`/`GEMINI.md` snippet pointing at the `mm deliver` tool). Only Layer 1 goes there; Layer 2 is fetched on demand through the tool.

## 6. Order and ownership
1. **Contract:** this file, signed off by both sides, then copied to `site-resend-api/docs/mm-context-mcp.md` together with the JSON schemas.
2. **mm (site-resend-api):**
   - sessions, context static and delta, local presence, mcp over HTTP and stdio, `mm setup`;
   - tests with an injectable FS for setup;
   - a Windows smoke.
3. **Agent (megamind-read-capability):**
   - a) DONE (a417b73): `<megamind_harness>` frozen at the first turn;
   - b) consume Layer 1 and Layer 2, behind `context_v1`;
   - c) Pi Megamind traffic goes through mm mcp, behind `mcp_v1`, and the client stops reading company tokens;
   - d) `peers_*` move to local presence, behind `local_messages_v1`;
   - e) the per-client setup table and its fixtures.
4. **e2e on Gabriel's Mac:**
   - a Pi session and a Claude Code session see each other and exchange a message and a transcript excerpt;
   - context Layer 1 is present and Layer 2 appears only when something changes (checked through the cache-hit tokens in the usage).

## Decisions (site-resend-api, 2026-12-05)
1. **Hub hello in V1:** for a mapped session opened with `hub_presence:"mm"`, mm sends hello/heartbeat/bye using the company's device credential. While the Agent manages its own hub presence, it opens with `hub_presence:"self"` and mm sends none of those calls.
   - Projectless sessions are never included in hello overlap detection. On a schema rollback, the down migration closes projectless presence rows before restoring the required project field. An image-only rollback leaves the relaxed schema in place: the older hub still rejects lazy hello with `project_id` required, which mm reports without forwarding the tool.
2. **10 s transcript fallback timeout.** Past the timeout the answer is `target_busy`. A target that answers late is ignored.
3. **Rules and SSH aliases for Layer 1 come from the hub, through existing data, with no new table in V1.**
   - The hub's `/ops` manual (`MEGAMIND_OPS_V1`), trimmed to its first ~600 tokens.
   - The labels of the company's machines the member is allowed to use, when they are configured.
   - Projects come from `list_projects`; the §8 map comes from mm.
   - mm caches each company's block and refreshes it at session open only.
   - A company without ops data simply has no rules block. mm prefs never hold rules.

## §9 daemon HTTP wire details (including the 2026-12-05 amendments)

See [`mm-context-v1.schema.json`](../contract/schema/mm-context-v1.schema.json). All routes use the loopback bearer guard. Optional response fields are omitted. Session IDs are UUIDs normalized to lowercase; timestamps are RFC 3339.

| Method and path | Body / query | Success |
|---|---|---|
| `GET /v1/status` | — | Existing status plus `features:["sessions_v1","context_v1","local_messages_v1","mcp_v1","hub_proxy_v1"]`. |
| `POST /v1/sessions` | `{session_id,harness,cwd,pid,label?,origin_session_id?,open_command_id?,hub_presence?}`. Harness: `pi`, `claude-code`, `codex`, `gemini` or `antigravity`. Presence: `self` or `mm` (default). | `200 {session_id,company?,project_id?,hub:{state,error?},context:{static:{hash,text}}}`. `state` is `mirrored`, `local_only`, or `failed`. A rejected V7 declaration is reported as `failed` with the hub error code; mm does not silently downgrade. Reopening keeps the original static context. |
| `GET /v1/sessions/{id}` | — | `200 {session_id,company?,project_id?,hub:{state,error?},hubs:{[company]:{state,error?}}}` for an open session. |
| `PUT /v1/sessions/{id}` | `{busy,note?,last_input_at?}`. Note ≤120 chars. | `204`. Omitted note clears it; omitted last input leaves it unchanged. |
| `DELETE /v1/sessions/{id}` | — | `204`, also if already absent. |
| `GET /v1/sessions/{id}/context/static` | — | `200 {hash,text}`. Frozen at open. |
| `GET /v1/sessions/{id}/context/delta` | `since` optional | `200 {hash,text}` or `204` if unchanged. Hashes are lowercase hex SHA-256 of the UTF-8 text. Delta ≤800 Unicode code points. |
| `GET /v1/local/sessions` | `from_session_id` optional | `200 {items:[{session_id,harness,label,cwd,project_id?,branch?,busy,state,note?,last_seen,other_account?}]}`, with `state:"busy"` or `"idle"`; `other_account` marks, for `from_session_id`, sessions of another account. |
| `POST /v1/local/messages` | `{from_session_id,to_session_id,body,reply_to?,ask?,steer?:{mode}}`. Body ≤8192 UTF-8 bytes; mode `queue` or `interrupt`. | `200 {id,state:"delivered" or "queued"}`. `403 not_your_session` for a steer of another account's session or a message to its ended session (§4). |
| `GET /v1/sessions/{id}/inbox` | `cursor` optional, `wait_s` optional integer 0–25 (default 0) | `200 {items:[{id,from_session_id,from_label,from_harness,body,reply_to?,ask?,steer?,created_at,control?}],cursor}`. Up to 32 items after the cursor, or from the first unacknowledged item if omitted or empty. |
| `POST /v1/sessions/{id}/inbox/ack` | `{cursor}` | `204`. Acknowledges the returned prefix. Retrying an ack is safe. |
| `PUT /v1/sessions/{id}/transcript` | `{turns:[{role,at,text}]}` (≤20 turns, ≤400 Unicode code points per turn) | `204`. Replaces the previous snapshot. |
| `POST /v1/local/transcript` | `{from_session_id,to_session_id,max_chars}` (`1–24000`) | `200 {turns:[{role,at,text}],text}`. Published excerpts take the latest turns within the character budget, joined by newlines for `text`. If unpublished, the receiver gets an inbox item with `body:""` and `control:{kind:"transcript",request_id,max_chars}`; a successful fallback returns `turns:[]` and the clipped `text`. |
| `POST /v1/local/transcript/{req}/result` | `{text}` (`req` is `control.request_id`) | `204`, including late or duplicate results, which are ignored. |
| `GET /v1/events` | Existing SSE query | `local_message` data is `{id,to_session_id}` on enqueue, including control items. `local_message_receipt` data is `{id,from_session_id,to_session_id,state:"delivered"}` on message ack. Payloads stay in the inbox. |

Failures use `{error,message}`: `400 invalid_request` (including an invalid cursor), `400 secret_detected` for local messages, `404 not_found` for missing session bindings, `409 target_busy` after a 10 s transcript timeout, and `429 local_capacity` if the session, queue, or waiting-poll limit is reached. Messages and cursor progress are stored privately under the daemon root by session ID. Reopening the same session ID under the same account restores the inbox and cursor unless a process mismatch or death is confirmed. An unknown PID birth or a lookup failure never discards either. Session bindings, transcript snapshots, and outstanding transcript controls are in memory.

Hub heartbeats use `hello` with refreshed `idle`, `note` and `last_input_at`; the hub links `origin_session_id` through `open_command_id`, not a standalone hello argument. The hub collision lookup uses project scope; the local lookup uses the Git common directory. Board tasks come from project `get_status`. Hub inbox counts and available ask titles come from read-only `get_status`; delta does not claim or acknowledge hub deliveries. Local inbox titles are short body previews. The launch packet is included when this daemon received it; otherwise the delta includes only launch identity. A disconnect or a read without `since` does not acknowledge it.

## Amendment 7: transparent hub proxy for Pi (`hub_proxy_v1`, agreed 2026-12-06)
Pi's hub channel needs more than the §3 surface. That includes hub `initialize` capabilities, the full `tools/list`, its own hello/bye with v7 fields (and `owner_id` read back), SSE intake, tools outside v8, and attachments. So V1.1 does not move Pi onto §3. Instead mm proxies the hub unchanged:
- `POST|GET {url}/hub/{company}/mcp` uses the company’s registered MCP endpoint. `GET {url}/hub/{company}/events` uses its registered SSE endpoint. Each SSE event is checked and flushed as it arrives; either side closing ends the stream.
- Relative to the registered hub API prefix, the other allowed paths are `POST /send`, `POST /chat`, `GET /chat/{id}/attachments/{name}`, `GET /messages/{id}/attachments/{name}`, `GET /requests/{id}/attachments/{name}`, `PUT /devices/ssh-key`, `GET /devices/ssh-profile`, `GET /devices/ssh-ca`, `POST /devices/ssh-cert` (see [access grants](access-grants.md)), and `GET /ops`. Other routes, traversal, and encoded slashes return `404 not_found`.
- **Auth and wire.** The local API guard applies (exact Host, no Origin, daemon bearer). mm injects the company device bearer, forwards no cookies or redirects, and forwards only `content-type`, `accept`, `mcp-session-id`, `mcp-protocol-version`, `last-event-id`, and `content-length` request headers. Response headers are limited to `content-type`, `mcp-session-id`, `mcp-protocol-version`, `retry-after`, `content-disposition`, `content-length`, and `cache-control`. Headers named by `Connection` are stripped on both legs before the allowlists apply. Successful GET attachment downloads stream with a body scan that holds back a bearer-length tail until the next read, so a bearer split across reads is caught. A download whose `Content-Length` exceeds 50 MiB returns `502 upstream_too_large`; once streaming has started, a download that contains the bearer, passes 50 MiB without a declared length, fails upstream or loses its lease aborts the connection instead of ending normally. Every other non-SSE response is checked for the device bearer and capped at 1 MiB regardless of media type or status; larger replies return `502 upstream_too_large`. SSE terminates before forwarding an offending frame.
- **Company and account binding.** Send `Megamind-Account` on every request. The value is the account the client session is bound to: the account of the enrollment it started from, **not** a live copy of `GET /v1/status`. A live copy would follow a switch and make the check useless. A missing header returns `400 account_required`. mm checks the captured account again when it acquires a device credential, without waiting for queued account operations; a mismatch with the active signed-in account, or an account switch or logout in progress, returns `409 account_changed`. If the company has no current device credential for that account, mm returns `404 not_found`. Switching accounts closes the old account’s proxy streams. Replacing or rotating a company’s device credential closes that company’s open streams.
- **Limits.** Uploads stream without buffering the request body. The proxy caps `/mcp` bodies at 1 MiB, `/devices/ssh-key` and `/devices/ssh-cert` JSON bodies at 64 KiB, and `/send` and `/chat` bodies at 25 MiB (`413 request_too_large`). At most 8 concurrent SSE streams per company and 32 overall are allowed (`429 local_capacity`). SSE frames are capped at 1 MiB. The upstream must send response headers within 15 seconds. Attachment streams have a 30-second downstream write deadline, renewed on progress. Account switch or credential replacement cancels blocked writes as well as upstream reads.
- **Error origin.** Errors generated by mm, including local authentication failures, carry `Megamind-Proxy: mm` and a flat `{error,message}` body. Responses passed through from the hub never carry that header, even if the hub supplied it.
- `/v1/status` includes `hub_proxy_v1`.
- Pi keeps `hub_presence:"self"` and does its own hello through the proxy, so mm never mirrors it. §3 `mcp_v1` stays for stdio clients.
- **Trust.** Same as §1: every holder of the daemon bearer is one principal, the OS user.

## Amendment 8: Desktop hub proxy (`hub_proxy_v2`)

`GET /v1/status` advertises `hub_proxy_v2` in addition to `hub_proxy_v1`. The
v2 allowlist adds these routes under `/hub/{company}`, relative to the hub's
registered API prefix:

| Method | Path | Request body limit |
| --- | --- | --- |
| GET | `/me/requests` | — |
| POST | `/me/requests/{id}/reply` | 64 KiB |
| GET | `/me/mentions` | — |
| GET | `/me/operator-grants` | — |
| DELETE | `/me/operator-grants/{target}` | — |
| GET | `/me/operator-audit` | — |
| POST | `/telemetry` | 64 KiB |
| GET | `/chat/channels` | — |

Amendment 7 applies unchanged: mm injects the device bearer, never follows
redirects, scans every response from these routes for the bearer with a 1 MiB
cap, and marks local errors with `Megamind-Proxy: mm`. Path IDs and targets
must be single segments; traversal and encoded separators are rejected. Query
strings pass through unchanged and cannot select a destination or method.

`Megamind-Account` is required. Desktop captures `status.account.id` when it
builds the company profile; it must not look up the active account afresh for
every request. On `409 account_changed`, reread status and rebuild the profiles
before retrying.

Deploy the hub updates for device-bearer channel listing and operator grant
revocation before Desktop starts using `hub_proxy_v2`. The feature is an mm
capability, not a probe of the hub's deployed version. The node proxy tests
verify forwarding and credential injection against a fixture; the server tests
exercise the real handlers and authorization. Node and server are separate Go
modules with internal-only test harnesses; a single end-to-end test would need
to launch both binaries and provision a real test directory and hub.

## Amendment 9: Account-bound company writes (`account_bound_company_writes_v1`)

mm 0.2.1 advertises this feature separately from `hub_proxy_v2`. It applies to
local prefs and project-folder writes, not the hub proxy. Clients must negotiate
the feature and send the originating `Megamind-Account`; see the
[local API](client-daemon.md#local-api) for the refusal and retry rules.

## Amendment 10: delivery into live sessions, labels, local starts (mm 0.3.0)

Everything that arrives for a session reaches the session's model by itself,
for every client, labelled once by mm.

**Labels.** mm builds one label line per item (`node/internal/labels`):
`[megamind] <kind> from <who> [person|agent|system] · company <slug> · project <id> · from session <uuid> · reply awaited: <title> (reply with id <id>) · id <id>`.
Hub `read_inbox` items carry the fields it is built from (`author_kind`,
`author_name`, `author_label`, `author_session`, `company`, `project_id`,
`title`, `reply_awaited`; see `contract/schema/read.schema.json`); mm adds
`label` to every item of a hub `read_inbox` result and of `GET /v1/sessions/{id}/inbox`.
A field the hub cannot tell is omitted, and so is its part of the label.

**Deliveries.** One door for local and hub items of a session:

| Method and path | Body / query | Success |
|---|---|---|
| `POST /v1/sessions/attach` | `{harness, cwd, pid, session_id?, label?}` | `200` open response. Returns the open session of that client process (same harness and pid) or opens one with `session_id`. The client's `mm mcp` and its hooks share one session. |
| `GET /v1/sessions/{id}/deliveries` | `wait_s` 0–25, `waiter=1`, `notices=1` | `200 {token?, items:[{key, source, company?, kind, id, label, text, wake, steer?, raw}], notices?}`. One delivery is outstanding per session: until acknowledged or for 45 s, nobody else gets those items. A newer `waiter=1` call supersedes an older one (`409 superseded`). Hub controls are answered by mm and never shown. |
| `POST /v1/sessions/{id}/deliveries/ack` | `{token}` | `204`. Commits the local cursor and each hub cursor (`read_inbox`). Call it only after the items entered the model's context. An unacknowledged delivery is handed out again after the lease. |

`notices` are one-line texts for the person, never for the model: person
items held for a project the person works in but has no live session in
(hub `read_inbox` → `waiting_for_project`). Each is shown once per session.

Hub inbox events on the company SSE stream wake the waiters of that
company's sessions at once (otherwise mm reads each hub every 10 s while a
waiter waits) and are published on `GET /v1/events` as
`hub_inbox {company, session_ids}`.

**Per client, installed by `mm setup` (`--no-hooks` skips this):**

| Client | Means | Idle session woken | Verified |
|---|---|---|---|
| Pi (Agent) | its extension (`agent/extensions/agent/mm.ts`) uses `/deliveries` (mm's `label`, ack after delivery, notices only to the person), publishes its transcript snapshot each turn, leaves hub controls to mm; falls back to the older inbox path on mm < 0.3 | yes (followUp/steer) | Agent 1.0.2, live against mm 0.3.0 |
| Claude Code | `~/.claude/settings.json` hooks: `SessionStart` and `UserPromptSubmit` add context, `Stop` continues the turn, an `asyncRewake` waiter (`mm deliver --event wait`) wakes an idle session | yes | 2.1.322, end to end |
| Codex | `$CODEX_HOME/hooks.json`: `SessionStart`, `UserPromptSubmit`, `Stop`; a detached waiter starts a turn on the thread through the Codex app-server control socket (`turn/start`, steering an active turn) | yes | 0.164.0, end to end |
| Gemini CLI | `~/.gemini/settings.json` hooks: `SessionStart`, `BeforeAgent` add context, `AfterAgent` continues | only at the next prompt or turn end | installed, not verified end to end |
| Antigravity | nothing that can inject | no | pull only: `read_inbox`, `read_inbox` |

Codex asks once, at startup, to review new hooks. Codex runs threads in its
app-server daemon and starts one `mm mcp` per daemon, so all threads of one
Codex daemon share one mm session; the waiter wakes the thread whose hook ran
last.

**Same identity.** `mm mcp --harness claude-code` uses
`CLAUDE_CODE_SESSION_ID`; hooks attach by client pid. A reply goes out from
the session that received the item.

**Local starts.** `start_session` with `cwd` (any absolute folder on this
computer, registered or not) and no `project_id`/`device` is handled by mm
without the hub: `POST /v1/local/sessions/start {from_session_id, cwd,
harness?, prompt?, title?, worktree?, wait_s?}` → `{command_id, state:
"started"|"launched", cwd, session?}`. Only the daemon bearer (the OS user)
reaches it; hub operator `open` keeps its company-folder rule. Only Pi starts
headless; `worktree` makes a fresh worktree of the folder's repository under
`.megamind-worktrees/`.

**Protections.** The hub refuses credentials in every write tool, whatever
the client (`omniWriteCarriesSecret`); mm refuses local messages with
secrets. A write from a session of one company into another company's hub
(`send_message`, `delegate_task`, `reply_request`, `task`, `start_session`, `steer_session`,
`post_note`) needs `cross_company:"<target slug>"`, which the tool schema says
to set only after the user confirmed; mm returns `cross_company_unconfirmed`
otherwise and records each crossing in `<root>/mm/logs/audit.jsonl` (no
content).
