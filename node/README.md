# mm: Megamind client daemon and CLI

`mm` is the only implementation of the Megamind client protocol on a machine. It handles:

- sign-in to one or more servers (OIDC PKCE in the system browser), whose companies are one account here;
- registration, rotation and self-revoke of the computer;
- the Agent company files;
- the local project → folder map;
- `inbox_open` v2 and the operator commands `open` and `close`;
- switching between the accounts signed in on the machine.

The App calls its local API. The Agent reads the files it writes.

The design, behaviour and decisions are in [docs/client-daemon.md](../docs/client-daemon.md). The wire contract is [docs/directory-contract.md](../docs/directory-contract.md).

Agent logins belong to the local Agent profile, not a Megamind company. `mm usage login` runs `agent auth login` in a private temporary profile and adds a name to `accounts.json` under the Agent locks. The first OAuth login for `anthropic` or `openai-codex` may become the default. For a provider supporting API keys, use `mm usage login PROVIDER NAME --api-key` and enter the key only at Agent’s prompt. A new key is saved but never activated automatically. Choose a login explicitly in Agent with `/accounts use PROVIDER NAME`.

### Check quota before delegating

`mm quota` lists local Agent accounts; in a terminal, without arguments, it opens the page Quota, where another login can be chosen. It queries only the Claude and Codex OAuth usage endpoints, not model inference or billing APIs. It does not refresh credentials or use another CLI’s login. `--json` prints `accounts` with provider, name (empty for unnamed), active, kind, state, optional reason and usage windows (`used` in percent, `resets` in Unix milliseconds).

`mm quota --check PROVIDER` checks only the profile default. Exit 0 means the reported windows have capacity. Exit 2 means limited or unknown: do not assume a paid fallback. Exit 1 means the check failed. Missing data stays unknown; Codex can explicitly allow a weekly-only plan. API keys are listed as unknown, not as zero use. This is a snapshot, not a reservation, model-specific guarantee or authorization to spend. It does not follow per-session overrides or change how workers launch.

### Desktop usage and account scope

`agent_providers_v1`: `GET /v1/agent/providers` lists the local Agent profile’s provider IDs and account labels (`name`, `default`; empty name for an unnamed login). Requires the local bearer and active `Megamind-Account`. Read-only: no credential fields, external calls, CLI fallback or session overrides.

`company_board_v1`: the board of each company whose `features` have it too. Through the hub proxy (`Megamind-Account`): `GET /hub/{company}/board?project=&state=open|taken|done|note&limit=&cursor=`, `GET /hub/{company}/board/{id}`, `POST /hub/{company}/send` with `to: "board"`, `POST /hub/{company}/me/requests/{id}/reply` and, for an owner, `PUT /hub/{company}/board/offers`. `/v1/events` sends `board` `{company, account, project, id}` for every post, reply and change of state. Shapes: `docs/design/company-board.md`.

`agent_accounts_v1`: `POST /v1/agent/accounts` `{action, provider, name, to?}` with `action` `use`, `rename` (to `to`), `remove` or `save` (names the current login; `remove` without `name` drops a login that has none). For every provider of the Agent profile. mm asks the Agent, which owns the files, and answers 204 only when the profile shows the change. Refusals: `409 in_use` (the current one, while others exist), `409 name_taken`, `409 login_not_saved`, `404 not_found`, `502 not_confirmed` (removing the only account needs Agent 1.6). Never returns a credential.

`usage_v1`: `GET /v1/usage` returns `{providers:[{id,unsaved,drift,accounts}]}`. The desktop gets display names, switchability, current selection and limit windows, never provider credentials or raw responses. `POST /v1/usage/switch` accepts `{provider,name}` and returns 204 only after the Agent profile confirms the switch. Both require the normal local bearer and the active `Megamind-Account` header. The Agent profile is per computer, not per company. Name unsaved logins first; resolve drift in Agent itself.

`account_outbox_v1`: supply the active `Megamind-Account` on `/v1/outbox` reads and actions. Other accounts' drafts are excluded and cannot be operated on through that binding. The auto-send setting is machine-wide. Older clients without the header retain the local machine-wide view for compatibility.

## Build and test

```sh
GOTOOLCHAIN=go1.26.3 go test ./...         # unit tests
./race.sh ./...                             # with the race detector; never plain `go test -race` on a Mac, it can leave children that spin
./build.sh                                  # dist/darwin-arm64/mm, dist/windows-amd64/mm.exe, dist/linux-{amd64,arm64}/mm
MM_TAGS=testing ./build.sh                  # test variant in dist-testing/, honours MEGAMIND_TEST_CA
../e2e/directory/mm.sh                      # against the real server
```

There are no dependencies outside the Go standard library. Every target builds with `CGO_ENABLED=0`.

## Use

One account, with the companies of every server you sign in to: `mm login` is
the only sign-in. `mm` alone, in a terminal, opens one screen with everything: what waits for you, who
works, the hive. Numbers change the page, `tab` the company, `?` shows the keys, `q` leaves. Outside a
terminal it prints the account, companies, integrations and the next step in one line
([docs/conta.md](../docs/conta.md)). The design is in [docs/design/mm-app.md](../docs/design/mm-app.md);
the pages are in `internal/workview` (`page_api.go` says what a page is), and `cmd/mm/app.go` runs them.

```sh
mm daemon &          # local API, sync loop, inbox_open runners
mm login megamind.acme.com   # opens the browser; --no-browser prints the URL
mm login megamind.beta.com   # another server: its companies join the same account
mm home megamind.example.org # a server for your personal sessions; without one they stay on this computer
mm companies
mm doctor            # is this computer ready? one state and the next step (--json, --company SLUG)
mm sync              # sync now, retrying companies that wait on a schedule
mm onboard           # preview folder matches and any moves, then confirm once
mm map --company lumen site ~/src/site
mm status
mm                   # the screen, at Home
mm work              # the same screen, at who works on what; n shows the network of who wrote to whom
mm hive              # the same screen, at the hive: its setup, what it does, what it asks you
mm approve           # what waits for your yes; mm approve setup once, for the fingerprint
mm channels          # the same screen, at Accounts: AI logins, GitHub, WhatsApp, Gmail, and what each project may read
mm integrations      # personal agents, Claude Code, Codex, Gemini, Antigravity, Muse, Pi: state
mm integrations connect codex     # or disconnect; --json for the Desktop (docs/integrations-cli.md)
mm setup             # MCP entry and delivery hooks of Claude Code, Codex, Gemini, Antigravity
mm deliver --harness claude-code --event prompt   # what the hooks run
mm accounts
mm usage save anthropic current  # name an existing unnamed Agent login before switching
mm usage login anthropic work    # browser sign-in; does not replace the active login
mm usage login google work --api-key  # Agent prompts; no key in command history
mm quota                         # local accounts, usage and resets
mm quota --check openai-codex --json  # check only the profile default
mm switch acc_…
mm logout            # leaves every server; mm logout megamind.beta.com leaves one
mm stop              # POST /v1/shutdown
mm update [--check]  # POST /v1/update; the daemon also updates itself
```

| Variable | Meaning |
|---|---|
| `MEGAMIND_DIRECTORY_URL` | Address of the server when `mm login` names none. |
| `MEGAMIND_HOME` | Root instead of `~/.config/megamind`, one per persona. |
| `MEGAMIND_VAULT=file` | 0600 file vault instead of the Keychain, Credential Manager or Secret Service. |
| `MEGAMIND_AGENT_COMMAND`, `MEGAMIND_AGENT_ARGS` | The headless Agent command. The default is `pi --mode rpc`. |
| `MEGAMIND_DESK` | `off` starts Agents headless even with herdr-core; an absolute path names the `herdr-core` executable. |
| `MEGAMIND_CHILD_IDLE_CLOSE` | How long a session opened for a task stays idle after delivering before mm closes it: `30m` (default), `45` (minutes) or `off`. |
| `MEGAMIND_TEST_CA` | PEM roots trusted for HTTPS. Only builds with `-tags testing` read it; release builds ignore it. |
| `MEGAMIND_AUTO_UPDATE=0` | No automatic update checks. `mm update` and `mm update --check` still work. |

**Several servers.** Each is asked and refreshed on its own: one that is away, or that ended the session, changes nothing for the others. Two companies of one name cannot be told apart, so the second is refused with a message. The rules, and what a server cannot do to another, are in [docs/client-daemon.md](../docs/client-daemon.md#servers-of-an-account).

**Self-update.** A release build installed where `install.sh`/`install.ps1` put it updates itself from the project's signed GitHub releases (docs/mm-releases.md, "Self-update"). It sends `Megamind-Mm-Version` to the server; a `Megamind-Min-Mm` answer above its version makes it update at once.

**Company sync.** mm registers the computer in every company of the account. A company whose registration or setup fails is retried on its own schedule (5 s doubling to 5 min after network errors and 5xx/429, 1 min doubling to 1 h after other refusals), so one blocked company does not keep the loop busy or delay the others. `mm sync` tries again at once.

**mm doctor.** Prints one state, the next action and one line per company; `--json` gives `{state, action, message, command?, company?, version, daemon{running, version?}, signed_in, companies:[{slug, name, state, action, message, command?, enrolled, stream?, reason?, detail?}]}` with no tokens, e-mails, device ids or paths. States: `signed_out`, `signing_in`, `daemon_stopped`, `personal`, `not_member` (with `--company`), `failed`, `not_enrolled`, `connecting`, `ready`. Only an enrolled company with a live stream in a running mm is `ready`. Exit status 0 for `ready` and `personal`, 2 otherwise. `mm sync` prints the same report after a sync, plus `sync{ok, message?}`.

Headless Agents started by this build stay running across daemon restarts and `mm stop`. The daemon that next opens the same root can still handle operator `close` for them. On Windows, the npm `pi.cmd` shim runs as `node.exe` directly; custom batch wrappers are not supported.

Upgrading from 0.2.0 does not replace a running `agent-host` or relaunch its
Agent. The new daemon can still send authenticated `close` to those v3 hosts,
but they keep their compiled three-second stop timeout. They also cannot honor
the new daemon's cancellation or expiry once a stop request has reached them.
The daemon itself stops scanning and does not send further requests after
cancellation or expiry. The longer stop budget and host-side cancellation
apply to hosts started by the new build, not to existing sessions.

To verify on macOS, start an Agent headless (no App handler), then run `launchctl kickstart -k gui/$(id -u)/br.com.ogtecnologia.megamind.mm` in the login session. Check that the Agent still has the same PID and session, then send an operator `close` and confirm it exits. Use an Agent started with the new build, not one inherited from an older release.

## MCP tools

`mm mcp` (stdio, used by Claude Code, Codex, Gemini, Antigravity) and the
daemon's `POST /mcp` (Pi) serve one tool tree, the catalog in
`contract/mcp-tools.json`:

- Read: `get_status`, `list_sessions`, `read_session`, `read_inbox`,
  `wait_for`, `search_workspace`, `list_projects`, `read_board`.
- Write: `send_message`, `reply_request`, `delegate_task`, `start_session`,
  `steer_session`, `stop_session`, `claim_area`, `release_area`, `post_note`.
- With Spaces on a hub: `list_spaces`, `read_space`, `set_space_work`.

With no company connected mm still lists and serves the local ones
(`get_status`, `list_sessions`, `read_session`, `read_inbox`, `wait_for`,
`send_message`, `start_session`, `steer_session`, `stop_session`). The company
tools appear when a connected hub lists them for this device. One address
space: a session id, 6+ hex prefix or label of this computer routes locally,
anything else (`@person`, `#channel`, a company session) goes to the company.

Local sessions belong to the account active when they opened. A label or
prefix only matches sessions of the caller's account (else it goes to the
company). Across accounts mm refuses `steer_session`, `stop_session`,
transcripts and messages to an ended session (`403 not_your_session`; no
heir is picked and no session is opened in that folder); a plain message to a
live session of another account by its full id is delivered, labelled as
coming from another account's session.

No tool takes a session id. A stdio connection is bound to the session it
opens; over HTTP, bind with `POST /mcp?session=<uuid>`. `?read_only=true` and
`?toolsets=read,write,sessions,board,spaces` narrow the list (stdio:
`mm mcp --read-only --toolsets ...` or `MEGAMIND_MCP_READ_ONLY`,
`MEGAMIND_MCP_TOOLSETS`). Onboarding is CLI only (`mm onboard`).

## WhatsApp and Gmail

Read only, on this computer. Nothing can be read until you allow a chat or a label for a
project, and nothing that arrives starts, changes or approves anything.

```sh
mm channels                                        # the page Accounts: choose the chat, then the project. Or by hand:
mm channels connect whatsapp                       # needs the program wacli; shows a QR code
mm channels connect gmail --client FILE            # FILE: OAuth client of type Desktop app, with the Gmail API on
mm channels allow whatsapp "Customers" --project site
mm channels deny whatsapp "Customers"
mm channels disconnect whatsapp                    # also deletes the login and the local copy
```

Your Agent reads them with `read_channels`; workers and teams do not have it. No message,
name, number or address goes to a company's server by itself. A conversation that read one
keeps its transcript, notes and title on this computer from then on, so other
sessions cannot read it. What you or your Agent write from it into a task does go there.

## Local heavy jobs (macOS pilot)

```sh
mm run --heavy -- cargo build
mm run --exclusive --timeout-ms 60000 --wait-ms 10000 -- ./check.sh
mm top
mm top --json
```

`--heavy` and `--exclusive` request the **same single slot** per OS user,
across accounts, worktrees and `MEGAMIND_HOME` values. No login or daemon is
needed. Use one flag and a literal `--` before the command. Other platforms
report these commands as unsupported. The slot is opt-in: nothing else in
`mm` (daemon, hosts, sync) takes it or reads memory pressure.

- On contention, stderr shows `mm: queued`. The wait defaults to 300000 ms;
  `--wait-ms 0` tries once. Expiry prints `mm: deferred` and returns 75
  without running the command. `--timeout-ms` starts **after** admission
  (default 0, unlimited); expiry prints `mm: timed out` and returns 124.
- Commands inherit stdin, stdout and stderr and run without a shell. Child
  exit codes pass through, including 75 and 124, without an extra diagnostic.
  Signal exits use 128 + signal. INT, TERM, HUP and QUIT are forwarded to the
  command's process group; timeout sends TERM. After 250 ms the wrapper
  sends KILL to that group and reaps the leader. Use noninteractive commands
  that stay in their group, not daemons or interactive terminal readers.
- `MM_RUN_ACTIVE=1` makes nested runs exec in place under the **outer**
  slot and deadline; inner wait and timeout options do not add limits.
  `CARGO_BUILD_JOBS` defaults to 4, preserving a smaller positive value.
  Direct `cargo` invocations with `-j`/`--jobs` outside 1–4 are refused,
  not rewritten. Shell scripts and arguments after Cargo's `--` aren't parsed.
- `mm top --json` emits `{"jobs":[],"pressure":"normal"}` when idle under
  normal pressure. Each job includes `id`, executable basename `label`,
  `state` (`queued` or `active`), `owner`, `queuedAt` and, once admitted,
  `child` and `admittedAt`. Memory pressure (`normal`, `warning`, `critical`
  or `unknown`) is advisory only. It never gates, suspends or kills work.

The close-on-exec `flock` and private 0600 records live in a 0700 directory
under `$(getconf DARWIN_USER_DIR)megamind-run-v1`. Records contain no argument
list or environment. If the wrapper crashes, the next contender checks the
recorded direct child's PID, UID and `ps` start time (second precision) before
admitting work. It does not signal an orphan or track descendants that outlive
that child. Stale records are hidden by `top` and pruned under the next lock.

## Local API

- `mm daemon` listens on `127.0.0.1:<random>`. It writes `{"url","token","pid","version"}` to `<root>/mm/api.json`, with mode 0600.
- Every request needs `Authorization: Bearer <token>` and the exact `Host`. Requests that carry an `Origin` header are refused.
- Bodies are JSON. Errors are `{"error","message"}`.

| Method and path | Purpose |
|---|---|
| `GET /v1/status` | Account, its servers and home, login state, number of companies, pending revocations, App subscribers, stream state for each company |
| `POST /v1/account/login` `{"open_browser"?, "site"?}` | Starts the sign-in, at another address too: that adds a server. Returns `202 {"authorize_url"}`. The end shows in `/v1/status`. |
| `POST /v1/account/logout` `{"site"?}` | Revokes the devices, removes the Agent files and sets `active.json` to `signed_out`. With `site`, only for that server. |
| `PUT /v1/account/home` `{"site"}` | Chooses the server of the personal sessions (`""`: none, they stay on this computer) |
| `GET /v1/accounts` | Accounts known on this computer: `id, email, name, active, signed_in, companies, servers` |
| `POST /v1/account/switch` `{"account"}` | Makes another signed-in account active. The old account keeps its session, companies, prefs and folder map; its devices are self-revoked (§6). |
| `POST /v1/shutdown` | Deletes `api.json`, answers `202` and stops the daemon (the clean stop on Windows) |
| `POST /v1/update` | Checks the releases now and installs a newer signed mm: `{"state": "up_to_date"\|"installed"\|"skipped"\|"disabled", "current", "latest"?, "waiting"?, "message"?}`. After `installed` the daemon restarts into it once nothing is in flight. |
| `POST /v1/sync` | Syncs now. Companies waiting on a retry schedule are retried (at most every 10 s). |
| `GET /v1/companies` | Companies with `origin`, `api_prefix`, `mcp_url`, `events_url`, enrollment, `auto_open`, the base folder and the project map. `sync_error` is mm's last failure. |
| `PUT /v1/companies/{slug}/prefs` `{"auto_open"?, "base_folder"?}` | Changes the local prefs and pushes §7 prefs (no paths) |
| `GET /v1/companies/{slug}/projects` | The hub catalog joined with the local folders |
| `PUT /v1/companies/{slug}/projects/{project}/folder` `{"folder"}` | Maps a project (canonical, local, not owned by another company) |
| `DELETE /v1/companies/{slug}/projects/{project}/folder` | Removes a project mapping |
| `GET …/people`, `GET …/conversations`, `GET …/conversations/{with}/messages`, `POST …/messages`, `POST …/requests` | Device-authenticated person chat and person-initiated requests (`chat_person_v1`, `person_requests_v1`); see [route examples](../REPORT-mm-chat.md). |
| `GET /v1/outbox`, `PUT /v1/outbox/settings`, `POST /v1/outbox/{id}/send`, `POST /v1/outbox/{id}/hold`, `DELETE /v1/outbox/{id}` | Auto-reply hold (`outbox_v1`): final `reply_request`/`task` results (`done`/`failed` + `result`) to requests from another person are held locally and auto-sent after 30 s unless held, edited or discarded. Changes emit `event: outbox {"company"}` on `/v1/events`. Replies to your own requests are never held. Held drafts persist in `outbox.json` (0600) and survive restarts. A final reply to a request that was never accepted is sent as `accepted` then the final status; any hub refusal returns `409 hub_rejected` and the draft stays held. |
| `GET/POST …/spaces`, `GET/DELETE …/spaces/{id}`, `POST …/spaces/{id}/join` or `leave` | Shared project spaces (`spaces_v1`), membership and live activity. Prefix: `/v1/companies/{slug}`. All mutations require `Megamind-Account`. |
| `POST /v1/companies/{slug}/rotate` | Rotates the device bearer |
| `POST /v1/device-commands/{id}/result` `{"ok", "terminal_handle"?, "error_code"?}` | The App's outcome for a device command it handled. `POST /v1/inbox-open/{id}/result` is the same route. |
| `GET /v1/onboard/plan` and `POST /v1/onboard/apply` | Preview and apply [project onboarding](../docs/project-onboarding.md#2-mm-onboard-mm--local-api) |
| `POST /v1/sessions/attach`, `GET /v1/sessions/{id}/deliveries`, `POST /v1/sessions/{id}/deliveries/ack` | Delivery into live sessions, with mm's labels ([amendment 10](../docs/mm-context-mcp.md#amendment-10-delivery-into-live-sessions-labels-local-starts-mm-030)) |
| `POST /v1/sessions` `{…, "space"?}`, `GET /v1/sessions/{id}/space` | Optional Space link hint `"<company>:<space_id>"` (`MEGAMIND_SPACE` for `mm mcp`/`mm deliver`); the response and `GET …/space` carry `space: {state: none\|pending\|linked\|rejected, company?, space_id?, reason?}`. Never fails the registration. See [Space sessions](../docs/space-sessions.md) (`space_sessions_v1`; per hub in `GET /v1/companies[].features`). |
| `POST /v1/local/sessions/start` | `start_session` in any local folder, without the hub |
| `GET /v1/local/sessions` | `{items, recently_closed}`: each session with `origin_session_id`, `opened_by` (`person`, `session`, `hub`; `session` also for one an Agent opened from its shell, with `origin_session_id` when known), `visibility` (`desktop`: a herdr-core terminal; `background`: headless; `other`: another terminal app), `terminal`, `activity` (`working`, `idle`, `done`), `idle_since`, `auto_close_at`, `kept` and `depth` (children follow their origin). Closed children carry `resume` (`pi --session <id>`). With `?from_session_id=` sessions of another account than that session's carry `other_account: true`. |
| `POST /v1/local/sessions/{id}/close` `[{"from_session_id"}]` | Ends a session's Desk terminal or the headless Agent mm started. With `from_session_id` (the `stop_session` tool) only the session's origin may close it (`403 not_your_child`), and only a session of the same account (`403 not_your_session`); `409 not_closable` for sessions in other apps. |
| `POST /v1/local/sessions/{id}/surface` | Stops a background (headless) session and returns `{session_id, cwd, argv}` to resume it in a tab |
| `GET /v1/events[?handle=inbox_open,operator]` | SSE: `get_status`, `account`, `companies`, `agent_launched`, `onboard`, `chat` (refresh this account/company), and `inbox_open` / `device_command` (handlers only) |

The prefs PUT and project-folder PUT/DELETE require `Megamind-Account` with
the originating account ID and the `account_bound_company_writes_v1` status
feature. See [account-bound company writes](../docs/client-daemon.md#local-api)
for errors and retry rules. `mm map` also refuses to write through an older
daemon or through a pane whose `MEGAMIND_ACCOUNT` is no longer active.

- An App that subscribes with `?handle=inbox_open` receives `inbox_open` frames: `{id, company, account, target, title, inbox_item, cwd, config_path, env, expires_at}`. It opens the Agent and posts the result.
- With `?handle=operator` (or a kind name such as `open`) it receives `device_command` frames for every other kind: `{id, kind, company, account, args, config_path, env, expires_at}`.
- If no handler takes a command, `mm` runs `inbox_open` and `open` (Pi only, `cwd` inside a folder of that company) itself and answers `close` only for Agents it started. Other kinds get `unsupported`.
- **Visible sessions.** Every Agent mm starts (local `start_session`, `open`, the `inbox_open` fallback) runs as a herdr-core terminal when herdr-core is installed (Megamind Desktop, `hc`): under the terminal of its origin session; else, if an App subscribes with `?handle=start_session`, in the Desktop space it names (`start_session` frame `{id, company, account, cwd, project_id, title, origin_session_id}`, answered with `terminal_handle: "herdr-space:<id>"` or `error_code: "no_space"`); else as a parentless terminal labeled `megamind.background` (the Desktop's Background group). Headless only without herdr-core or for a persona root. The prompt is never in argv: mm hands it to the new session as its first local message (`[megamind] task from …`).
- **Life cycle.** A session opened for a task closes when it delivered (worked, then stopped) and stayed idle for `MEGAMIND_CHILD_IDLE_CLOSE`. When its origin closes, it closes at once if idle, else when it stops. A Pi session that another Agent opened by itself from its shell (a test script, a detached tmux) closes after the same idle time, worked or not; mm recognizes it by its parent processes or by the mark the Agent's shell tool leaves in the environment (`internal/engine/session_opener.go`). A session under a terminal app, or in a tmux session someone attached to, is the person's and never closes on its own. A terminal the person kept as a tab (another `herdr.space` than the one mm set, or `megamind.keep`) never closes on its own. History stays in the Agent (`pi --session <id>`).
- An `open` with `project_id` is resolved through the local map first. If `start_session` requested a `worktree`, mm creates it inside the mapped Git repository; the App or headless launcher gets the resolved `cwd`. An origin UUID is passed in `MEGAMIND_ORIGIN_SESSION`. The presence hello reports mapped project ids, never the folders.

## Layout

| Package | Role |
|---|---|
| `cmd/mm` | CLI and daemon entry point |
| `internal/engine` | Account session, its servers (`servers.go`), sync and enrollment, prefs and folder map, inbox runners, headless launcher, event bus |
| `internal/localrun` | Local macOS heavy-job slot and `top` snapshot |
| `internal/remote` | Wire client: sign-in, account API, company device routes, MCP `tools/call`, SSE |
| `internal/agentfiles` | The Agent file layout and its `JSON.stringify`-exact encoder |
| `internal/vault` | OS secret stores and the file vault |
| `internal/api` | Local API server and client |
| `internal/fsx`, `internal/paths` | Atomic private files, the root lock, `MEGAMIND_HOME` |
| `internal/fake` | In-memory server for the unit tests |
