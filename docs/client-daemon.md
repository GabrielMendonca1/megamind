# Client daemon `mm`

Status: first implementation, 2026-12-03. Decision: work order, "Client architecture decision 2026-12-03".
Code: `node/`. Wire contract: [directory-contract.md](directory-contract.md).

`mm` is one Go binary (CLI and daemon). It is the only implementation of the Megamind client protocol on a machine:

- sign-in to one or more servers (§2);
- the account API of each (§3);
- registration, rotation and self-revoke of the computer (§5, §6);
- the Agent company files (§6);
- device prefs (§7);
- the `inbox_open` v2 loop (§8) and the operator commands `open` and `close`;
- switching between the accounts signed in on the machine.

The App becomes a client of the local API below. The Agent stays as it is and reads the files that `mm` writes.

## Servers of an account

A person is **one account on this computer, with companies that come from
several servers**. Each server is a separate Megamind (ARCA's on ARCA's machine,
Omni's on Omni's), with its own accounts, sign-in and address. Nothing is in the
middle. The Agent and the App see one active account and its companies, in the
same files and routes as with one server. Code: `node/internal/engine/servers.go`.

- `mm/state.json` keeps, in each account, `servers`: the address, the person's
  account there (id, e-mail and name, which may differ), whether it is signed in,
  and its last error. The refresh token (vault), the access token (memory) and
  the serialization of refreshes are per server.
- The account's own id on this computer is the id at its first server. It is only
  a name here: what a server says about "its" account is compared with the id at
  that server.
- **A company's server is the origin of its `mcp_url`.** A list with a company at
  another address is refused as a whole.

**Another server or another person.** `mm login <address>` decides like this, in
order:

| The sign-in is | Then |
|---|---|
| at a server of the active account, with the same identity there | it refreshes that sign-in |
| the identity of another account that is signed in on this computer | it switches to that account |
| at a server the active account does not use | it adds the server to the active account |
| at a server of the active account, with another identity there | another person: it switches to their account, new if needed |
| made while nobody is active | the account that had this identity, else a new one |

So a second person whose server the active account does not use runs `mm logout`
first. `mm login` says which server it added and how to undo it. To join two
accounts of one person: `mm switch` to the second, `mm logout`, `mm switch` back,
`mm login <its server>`.

`mm login` without an address goes to the server that needs a sign-in, else to the
first. `MEGAMIND_DIRECTORY_URL` is the address when nobody signed in yet.

**One server failing changes nothing for the others.** The servers are asked at
the same time. One that does not answer keeps its companies listed, with their
devices and files, and a `sync_error`; the sync succeeds if any other answered.
One that ends the session needs `mm login <address>`; mm grants no lease, MCP call
or runner for its companies until then, as before for the whole account. A
removal, a refusal or a change of address only touches companies of that server.

**The same company name twice.** Companies are addressed by slug (`arca:@leo`), so
the first one keeps it. The second is left out, with a message that names both
addresses, in `mm login`, `mm status` and `servers[].error`. After the person leaves
the first server the name is free; the folders chosen for the first company do not
pass to the second.

**The home.** Personal sessions (outside company projects) stay on this computer. A
person who wants them on a server, for their personal agents, chooses it: `mm home
<address>`. It may be a server without any company, their own. mm never chooses, not
at the first sign-in, not when the home is left, not when it comes from 0.5.0: a
company's server must not see what a person does outside that company. While there is
no home, `mm login`, `mm status`, `mm home` and the App's account line say so. When the
home changes, or with `mm home none`, the old one forgets this computer. A session in a
project folder of a company of another server is never reported, also after that
company is gone.

**A server is trusted for its own companies only.** What a malicious or broken
server B cannot do to A, and the test that proves it (`servers_test.go`):

| B tries to | Stopped by | Test |
|---|---|---|
| list a company at an address of A and get A's credentials | the origin check above | `TestServerListsOnlyItsOwnAddress` |
| get a refresh token, access token or device credential of A | keys per server; no redirects; one address per credential | `TestCredentialsStayWithTheirServer` |
| take a slug A has | the first one keeps it, also while A is away | `TestSecondServerCannotTakeAName` |
| make this computer revoke or register at A | a list changes only its own companies | `TestSecondServerCannotChangeTheFirst` |
| receive personal sessions or send commands to them | only the home is told and asked | `TestPersonalSessionsOnlyAtHome`, `TestReportDoesNotOutliveItsHome`, `TestFoldersOfALeftCompanyAreNotReported` |
| speak as the owner in sessions of A, open or close them | owner messages are checked against the identity at B; folders and sessions of A are out of reach | `TestSecondServerCannotSpeakAsOwnerInTheFirst` |
| take over a local account by using its id | the id is a name; a taken one is not reused | `TestLoginAddsOrSwitches` |
| receive an answer held for a company of A, by using its name later | a held answer keeps its server | `TestHeldAnswerStaysWithItsServer` |
| add skills to a company of A | only rows of its own companies count | `TestAgentsAndSkillsPerServer` |

**From mm 0.5.0.** It knew one site and could have companies at other addresses.
`from050.go` turns those addresses into servers with the token it finds
([mm-releases.md](mm-releases.md), "The bridge for mm 0.5.0"). It reads only
version 1 of the state.

## Files and state

| Path (under the root) | Owner | Content |
|---|---|---|
| `active.json` | mm → Agent | `{"account":…}`, `{"signed_out":true}` or `{"personal":true}` |
| `accounts/<account>/companies/<slug>.json` | mm → Agent | `{"slug","name","account","mcp_url","events_url","token_file"}` in `JSON.stringify` form |
| `accounts/<account>/companies/<slug>.token` | mm → Agent | the device bearer and `\n` |
| `mm/state.json` | mm | accounts with their servers, home, companies, devices, prefs, the project → folder map, and pending revocations. It holds no secrets. |
| `mm/api.json` | mm → App | `{"url","token","pid","version"}` of the local API. It is deleted on exit and by `POST /v1/shutdown`. |
| `mm/lock` | mm | the process lock. One engine runs for each root. |
| `mm/hosts/<command>.json`, `mm/hosts/<command>.lock` | mm Agent host | Private loopback address, control key, and Agent PID/birth; a per-command host lock. The endpoint record is removed when the host exits normally. |
| `mm/logs/agent-<command>.log` | mm | the output of each headless Agent |
| `mm/onboard/<plan_id>.json` | mm | Private onboarding rename journal and applied result, used for undo and idempotent retries. |
| `mm/vault.json` | mm | only with the file vault (see below) |

- The root is `~/.config/megamind`, or `$MEGAMIND_HOME` when that is set. It must be an absolute path.
- Folders are 0700 and files are 0600. Every write is atomic (temp file, fsync, rename).
- On Windows mm replaces the DACL on protected folders with one inheritable full-control entry for the current user SID, discarding other inherited and explicit grants. Host records are created as new temporary files in that directory and renamed in place, so they inherit only that entry. This does not protect against administrators or processes running as the same user.
- The Agent file layout and bytes match the App's `company-files.ts` and the Agent reader `extensions/megamind/profile.ts`. Fixture: `node/internal/agentfiles/testdata`.

**Personas.**
- Two personas run on one machine with two roots, for example `MEGAMIND_HOME=/tmp/p2/.config/megamind`. Each root has its own daemon, local API, vault namespace and files.
- The Agent reads `$HOME/.config/megamind`. When the root has the form `<home>/.config/megamind`, a headless Agent therefore runs with `HOME` (or `USERPROFILE` on Windows) set to `<home>`.
- An App or Agent started by hand for a persona needs the same `HOME`.

## Secrets

The secrets are account refresh tokens and device bearers. They are stored in the OS store behind `vault.Vault`.

| OS | Backend |
|---|---|
| macOS | The login Keychain through `/usr/bin/security`. Values are hex-encoded, and the add command goes through stdin (`security -i`), so no secret appears in argv. |
| Windows | Credential Manager (`CredWriteW`/`CredReadW`, generic, `CRED_PERSIST_LOCAL_MACHINE`). |
| Linux | Secret Service through `secret-tool` when it exists and a session bus is reachable. Otherwise `mm/vault.json` (0600). |

- **A write the OS store refuses** (the Mac goes to sleep, the Keychain is locked) goes to `mm/vault-pending.json`, sealed with AES-GCM under a key that is itself in the OS store. The next read of that value moves it to the store and removes the file. Without it a refresh token, spent at the server before its successor is stored, would be lost and the person signed out.
- **A Keychain that cannot be searched** (the login session is broken) is an error, never a missing token: mm keeps the sign-in and tries again. When mm starts it signs in again with a token that is still in the store.
- `MEGAMIND_VAULT=file` forces the file vault. The tests and the e2e harness use it.
- Entries are namespaced by a hash of the root, so personas never share secrets.
- Access tokens live only in memory.
- Each device bearer is also written to `<slug>.token`, because the Agent contract (§6) reads it from there.

## Protocol behaviour

**Login.**
- The server is the address given to `mm login`, or `MEGAMIND_DIRECTORY_URL`. It must be a bare HTTPS origin. See "Servers of an account" for what a second one does.
- `megamind-app` uses PKCE S256 with `state` and `nonce` and a loopback redirect `http://127.0.0.1:<port>/callback`. The system browser opens the authorize URL, or the user does it with `--no-browser`.
- The ID token is verified with EdDSA. The JWKS is cached for 10 min and refreshed once on an unknown `kid`. The checks are `iss`, `aud`/`azp`, `exp`, `nonce` and `sub`. After that the account must match `/api/me`.

**Refresh (§2.3).**
- The refresh token is deleted from the vault before it is sent, so a spent token is never reused.
- The token is restored only when the request certainly did not reach the server: a failed dial or DNS lookup, or a 429.
- Any other failure signs the account out of that server.

**Sync.** The daemon normally syncs once a minute. After failures the loop backs off from 5 s to 1 min. Each company has a separate retry timer for failed enrollment or setup (transient error: 5 s to 5 min; other refusals: 1 min to 1 h). An explicit sync may retry after 10 s. Each sync:
1. reads `/api/me/companies` of every server at the same time, which must validate;
2. for each server that answered, drops every device whose company left its list or changed `mcp_url` or `api_prefix`;
3. writes `active.json`;
4. registers this computer in each company where it is not yet;
5. rewrites the Agent files and pushes dirty prefs;
6. retries pending revocations.

**Registration (§5).**
- `mm` creates a bearer and stores it as a pending revocation **before** `POST /api/me/companies/<slug>/devices`.
- It retries once on a network error or a 5xx. Only after that does the bearer become the device.
- The label is `<machine name> Megamind` (up to 80 characters, keeping the suffix). On macOS it uses `scutil`’s `ComputerName` then `LocalHostName`; Windows uses `COMPUTERNAME`; Linux uses the system hostname. An empty name or IP address becomes `Mac`, `Windows PC`, or `Linux`.

**Removal.**
- A company that leaves `/me/companies` loses its files at the next sync.
- A 401 or 403 from the hub (on SSE, polling, hello, catalog or result) removes the files at once and queues the bearer for revocation. A sync then decides whether to enroll again.
- In the e2e harness the files are gone in under 1 s after the owner removes the member.

**Sign-out (§6).** `mm logout` leaves every server; `mm logout <address>` does steps 1, 2, 3, 5 and 6 for the companies of one.
1. The runners stop.
2. Every bearer moves to pending revocation.
3. The Agent files are deleted.
4. `active.json` becomes `signed_out`.
5. The refresh tokens are deleted.
6. Each pending revocation calls `POST <api>/devices/self/revoke`, with backoff from 1 min to 1 h, until it succeeds.

A 401 counts as final only if a probe with the same bearer is also refused (see "Gaps").

**Rotation.**
- `POST <api>/devices/rotate` runs from the local API or with `mm rotate`. The daemon also rotates a bearer once it is 30 days old.
- A network error or 5xx is retried once with the old bearer. The hub's 2-minute grace window returns the same credential.
- If the vault cannot store the new bearer, mm first ends the device's proxy streams, MCP hub calls and inbox runner, then self-revokes the new bearer (or queues the revocation when that fails), removes the company's device and Agent files, and enrolls again at the next sync.

**Account switch (§6).**
- Every account that signed in on the machine stays in `mm/state.json`, with its servers, its last company list, its prefs and its project map. Its refresh tokens stay in the vault until a sign-out of that account or a refused refresh.
- `POST /v1/account/switch` (or `mm switch`, or a login of another person) first refreshes the target account, at any of its servers. If that fails, nothing changes and the answer is `409 sign_in_required`.
- Then the old account goes through the §6 steps: its runners stop, its devices go to self-revoke, its Agent files are deleted and `active.json` is rewritten. Its session, companies, prefs and folder map are kept.
- The new account then syncs and enrolls a new device for each company. Switching back enrolls new devices again, because §6 revokes devices on a switch.

**Prefs (§7).**
- `PUT <api>/me/device-prefs` sends `{"auto_open","home_set","os"}` after enrollment and after each change.
- The base folder, scan roots and project map are local only.

**Inbox (§8).** Each enrolled company of the active account has a runner:
- **presence:** a `hello` every 60 s, and at once after a folder map change, with `harness:"desktop"`, `features:["inbox_open_v2","operator_open_project","operator_open_worktree","operator_open_origin","session_results_v1"]`, `mapped_projects` (the mapped project ids of that company, never the folders) and project `desktop`;
- **events:** the company SSE stream. Every frame triggers a poll, because the hub announces `inbox_open` as `control`. A stream that is idle for 60 s is reconnected.
- **reconnect:** backoff from 1 s to 60 s with jitter, or 60 s after a 429;
- **polling:** every 15 s while SSE is down, and every 60 s while it is up.

**Commands.**
- `GET <api>/device/commands` claims the commands of this device.
- `inbox_open` args are parsed strictly, and a `cwd` or `prompt` field makes them invalid.
- The target is resolved through the local map with the App's gate: `auto_open_off`, `home_not_set`, `project_not_mapped`. The path is then canonicalized again, and a missing, moved or foreign folder gives `path_rejected`.
- Every other kind (`open`, `close`, and any later operator kind) is an operator command. See "Who runs operator commands".
- The result goes to `POST <api>/device/commands/<id>/result` before `expires_at`.

**Who opens the Agent.**
- If an App subscribes to the local event stream with `handle=inbox_open`, it receives the command. Its result is forwarded to the hub. Without an App result within 2 min (or before expiry) the hub gets `execution_failed`.
- Otherwise `mm` starts the Agent headless:
  - the command is `pi --mode rpc` in the mapped folder;
  - the environment has `MEGAMIND_CONFIG=<company json>` and `MEGAMIND_SPAWN_COMMAND=<command id>`;
  - a detached `mm agent-host` keeps stdin open and owns the log and Agent process handle;
  - the result is `terminal_handle: "headless:<pid>"`, where `pid` is the launched process (which may be a wrapper);
  - `MEGAMIND_AGENT_COMMAND` and `MEGAMIND_AGENT_ARGS` override the command.
  - Windows runs the Node executable and script directly for recognized npm `.cmd` shims, so the recorded PID is the PID the Agent reports. Unrecognized batch wrappers fail the launch; configure a real executable instead.

The host starts in its own Unix session (outside the launchd job's process group) or detached from the Windows console. Stopping or restarting the daemon does not close the Agent's stdin. A replacement daemon discovers live hosts under the same root when it needs them; it does not start a second Agent for a command that already has a live host. A daemon startup timeout does not kill the host: it retains the command lock and owns the Agent until it publishes a reachable endpoint or stops and reaps the Agent on publication failure. Host control uses mutual HMAC authentication over IPv4 loopback with a private per-host key and fresh nonces on both ends. A stale record does not authorize a signal to any process. Operator close gives all host discovery and control one budget (at most 12 seconds, shortened by command expiry or runner cancellation). New hosts honor that expiry and stop on client disconnect where termination has not already happened. Already-issued signals cannot be undone.

A 0.2.1 daemon can control surviving 0.2.0 v3 hosts without restarting their Agents. Those hosts still have the three-second stop timeout and cannot cancel a request they already received. Do not relaunch existing sessions to pick up the new behavior. Hosts with an incompatible protocol are not trusted by the new daemon.

**Who runs operator commands.**
- If an App subscribes with `handle=operator` (every kind except `inbox_open`) or with the kind name (`handle=open`), it receives a `device_command` frame. It runs the command and posts the result to `POST /v1/device-commands/{id}/result`. `mm` forwards the result to the hub. Without a result before `expires_at` the hub gets `execution_failed`.
- Otherwise `mm` runs what it can headless:
  - `open` with `harness: "pi"`: the `cwd` must be inside a folder of that company on this computer (its base folder or a mapped project) and not inside another company's folder, else `cwd_not_registered`. `mm` starts `pi --mode rpc` there with `MEGAMIND_CONFIG` and `MEGAMIND_OPEN_COMMAND_ID=<command id>`. A `prompt` (with `skill` as `/skill:<name> <prompt>`) is sent as an RPC `{"type":"prompt","message":…}` line on stdin. The result is `headless:<pid>`.
  - `open` with `claude` or `codex`: `unsupported`.
  - `close`: the authenticated host checks the OS process table. The reported `pid` must be the launched process or a live descendant, and `pid_birth` must be within 5 s of that PID's OS start time. If the host cannot verify the match, the result is `not_found`. This also works after a daemon restart. On Unix, the reported PID must still belong to the launch process group. The host keeps the group leader unreaped while sending `SIGTERM`, then `SIGKILL` after 250 ms, and confirms that the reported process exited before reporting success. Unix process verification uses `/bin/ps` (falling back to `/usr/bin/ps` if missing); if neither can verify the process table, the host fails closed. Windows uses `taskkill /T /F`.
  - Any other kind: `unsupported`.
- An `open` with `project_id` (instead of `cwd`) is resolved through this company's map before anything else: the App subscriber or the headless launcher receives the same args with `cwd` set to the mapped folder and no `project_id`. A missing mapping gives `project_not_mapped`; a folder of another company gives `path_rejected`. The auto-open prefs do not apply (directory contract §8.1).
- For `open` with `worktree`, mm runs Git in the mapped repository root and creates `.megamind-worktrees/<command_id>` inside it before offering the command. mm disables Git hooks and fsmonitor for provisioning; a symlinked `info` directory or `info/exclude` file is not updated. Existing branches and unrelated directories are not overwritten. A retry reuses the registered worktree at that exact path and branch; the command runner ignores duplicate deliveries. A non-root mapping gives `worktree_not_repo`, an unresolvable starting commit gives `worktree_bad_base`, and a failed add (including a branch or path collision) gives `worktree_failed`. A redirected path is rejected.
- When the desktop advertises `operator_open_origin`, the hub can send `origin_session_id` in `open` args. mm adds `MEGAMIND_ORIGIN_SESSION=<UUID>` to both launch environments. It consumes `project_id`, `worktree`, and `origin_session_id` rather than adding them to the App args. `MEGAMIND_OPEN_COMMAND_ID` stays unchanged.
- With `session_results_v1` announced, an `open` with a prompt comes with `task_id`, beside `args`. mm answers that task for the session it opens (`node/internal/engine/session_results.go`): it calls `reply_request` as the session, with `status` `in_progress` for a turn that ended or an error and `failed` for a session that is gone, the text (at most 8 KiB) in `result`, and `_meta["megamind/task"] = {ended_by?, seq, interrupted?, excerpt?, stopped?}`. `seq` grows with every change and is the same when a call is sent again. What the server did not take is kept in `<root>/mm/started-tasks.json` and sent later. The session itself may report with `reply_request` on the same id.
- Malformed `open` args give `invalid_request`, and malformed `close` args give `not_found`, as in the App executor.

## Local API

- **Transport.** HTTP on `127.0.0.1`, on a random port. `mm daemon` writes `{"url","token","pid","version"}` to `<root>/mm/api.json` (0600, in a 0700 folder) and deletes it on exit.
- **Authentication.**
  - Every request needs `Authorization: Bearer <token>`.
  - The `Host` header must equal the listener address, which stops DNS rebinding.
  - A request with an `Origin` header is refused, so browsers cannot call the API.
- **Errors.** `{"error":"<code>","message":"…"}`.
- **Stop.** `POST /v1/shutdown` deletes `api.json`, answers `202`, then stops the daemon like SIGTERM: runners stop, the event streams end and the lock is released. Windows has no SIGTERM for the App to send, so the App uses this route. `mm stop` calls it and waits for the lock.
- **Bodies.** Bodies are JSON. Unknown fields are refused.

| Method and path | Body | Answer |
|---|---|---|
| `GET /v1/status` | – | `StatusView`: `features, version, pid, root, vault, site, servers[{site, account{id,email,name}, signed_in, companies, error?}], home?, signed_in, account{id,email,name}|null, login{state: idle|pending|done|failed, site?, error?, authorize_url?}, companies, pending_revocations, app_subscribers, streams{slug: starting|connecting|sse|polling|denied}`. `signed_in` is true while one server is signed in; `site` is the first server (the pages of a company are at its `origin`); `home` is absent while personal sessions stay on this computer. |
| `POST /v1/account/login` | `{"open_browser"?: bool (default true), "site"?: "https://…"}` | `202 {"authorize_url"}`. Another address than the account's adds a server. Completion appears in `GET /v1/status` `login.state` and in an `account` event. `409` if a login is running. |
| `POST /v1/account/logout` | `{"site"?: "https://…"}` | `200 StatusView`. Signs out the active account only, of one server or of all. `404 unknown_server`. |
| `PUT /v1/account/home` | `{"site": "https://…"}` | `200 StatusView`. The server that receives the personal sessions; `""` for none. `404 unknown_server`. |
| `GET /v1/accounts` | – | `[{id, email, name, active, signed_in, companies, servers}]`, the active account first. `signed_in` is false when the account must sign in again. `companies` counts the last company list. |
| `POST /v1/account/switch` | `{"account": "<id>"}` | `200 StatusView`. `404 unknown_account`, `409 sign_in_required` (nothing changed), `502 switch_failed`. If only the sync after the switch fails, the answer is still `200` and the daemon retries. |
| `POST /v1/shutdown` | – | `202 {"stopping": true}` |
| `POST /v1/sync` | – | `200 [CompanyView]`, or `502` with the failure. Requests an explicit sync. |
| `GET /v1/companies` | – | `[CompanyView]`: `slug, name, role, origin, api_prefix, mcp_url, events_url, enrolled, user?, device_id?, config_path?, auto_open, base_folder?, projects{project_id: folder}, stream?, sync_error?`sync_state` from the site (`ready`, `pending`, `link_required`, `failed`), omitted with older sites. This endpoint reads cached state. `origin` is the HTTPS origin of `mcp_url`: the company's server. `api_prefix`, `mcp_url` and `events_url` are the registered `/me/companies` values. |
| `PUT /v1/companies/{slug}/prefs` | `{"auto_open"?: "projects"|"all"|"off", "base_folder"?: "<abs path>"|"", "scan_roots"?: ["<abs path>"]}` | `200 [CompanyView]`. Pushes §7 prefs. `""` clears the base folder; `[]` clears the company’s extra scan roots. |
| `GET /v1/companies/{slug}/projects` | – | `[{id, title, repos[], source?, repo_keys[]?, folder?}]`. The hub catalog (`list_projects`, hidden projects dropped) joined with the local map. |
| `PUT /v1/companies/{slug}/projects/{project}/folder` | `{"folder": "<abs path>"}` | `200 {"folder": "<canonical>"}`. The folder must be an existing local directory and must not belong to another company. |
| `DELETE /v1/companies/{slug}/projects/{project}/folder` | – | `204` |
| `GET /v1/companies/{slug}/people`, `…/conversations`, `…/conversations/{with}/messages[?since=]` | – | Person directory, visible previews and message pages (`chat_person_v1`). |
| `POST /v1/companies/{slug}/messages` | `{"to":"@handle or space:<id>","body":"text","reply_to"?:"message id"}` | `200 {message_id, channel}`; requires `Megamind-Account`. `chat` SSE hints identify the account/company to refresh. |
| `GET /v1/companies/{slug}/spaces[?project=]`, `…/spaces/{id}` | – | Company-visible shared spaces with members and live project agents (`spaces_v1`). |
| `POST …/spaces`, `POST …/spaces/{id}/join`, `POST …/spaces/{id}/leave`, `DELETE …/spaces/{id}` | Create: `{"project","name","branch"}`; otherwise none | `200 {id}`; requires `Megamind-Account`. See [JSON examples](../REPORT-mm-chat.md). |
| `POST /v1/companies/{slug}/rotate` | – | `200 {"rotated": true}` |
| `POST /v1/device-commands/{id}/result` | `{"ok": bool, "terminal_handle"?: string, "error_code"?: string}` | `204`, or `404` when no command waits |
| `POST /v1/inbox-open/{id}/result` | same | the same route under its first name |
| `GET /v1/onboard/plan?company=<slug>` | – | `200 OnboardPlan`; `company` is optional. |
| `GET /v1/onboard/scan-roots` | – | `200 {roots:[abs paths]}`: the device-wide additional scan roots. |
| `PUT /v1/onboard/scan-roots` | `{roots:[abs paths]}` | `200 {roots:[abs paths]}`. Replaces the device-wide list; `[]` clears it. |
| `POST /v1/onboard/apply` | `{plan_id, accept:[project_ids], layout:{slug:"keep" or "organize"}, clone:[project_ids]}` | `200 {applied:[project_ids], moved:[{from,to}], cloned:[project_ids], failed:[{project_id,error}]}`; `409 plan_stale` or `404 not_found`. |
| `POST /v1/onboard/undo` | `{plan_id}` | `200 {moved:[{from,to}]}` with reversed pairs; `404 not_found` for an unknown journal. Does not delete clones. |
| `GET /v1/events[?handle=…]` | – | an SSE stream. `handle` takes `inbox_open`, `operator` or a kind name; it repeats or is comma-separated (`?handle=inbox_open,operator`). An unknown form is `400`. |

**Account-bound company writes (mm 0.2.1).** Before enabling prefs PUT or
project-folder PUT/DELETE, check that `GET /v1/status.features` includes
`account_bound_company_writes_v1`. If not, do not send the write. Send one
`Megamind-Account` header with the ID of the account whose profile originated
the operation. An absent or empty header returns `400 account_required`; a
nonmatching account or a signed-out daemon returns `409 account_changed`.
These refusals do not change local state or trigger hub writes or presence
updates. The check and mutation are serialized with account transitions;
any resulting asynchronous presence update is tied to the original account.
Discard a stale operation; never retry it with a different account ID.
Success responses are unchanged.

**Events.** The stream sends these frames. Keepalive comments come every 25 s.

| Event | Who gets it | Data |
|---|---|---|
| `get_status` | every subscriber, first | `StatusView` |
| `account` | every subscriber | `StatusView`, after a login, logout or sign-out |
| `companies` | every subscriber | `[CompanyView]`, after a sync or a device change |
| `onboard` | every subscriber | `OnboardPlan`, after login or enrollment of a new company. No changes are applied. |
| `agent_launched` | every subscriber | `{id, company, cwd, terminal_handle}`, after a headless launch |
| `inbox_open` | `handle=inbox_open` subscribers only | `{id, company, account, target, title, inbox_item, cwd, config_path, env{MEGAMIND_CONFIG, MEGAMIND_SPAWN_COMMAND}, expires_at}` |
| `device_command` | `handle=operator` or `handle=<kind>` subscribers only | `{id, kind, company, account, args, config_path, env{MEGAMIND_CONFIG, MEGAMIND_OPEN_COMMAND_ID (open only), MEGAMIND_ORIGIN_SESSION (when supplied)}, expires_at}`. For `open`, see the argument rewrite above. |

For `inbox_open` the App starts `pi` in `cwd` with `env`. For `device_command` it runs its executor with `kind`, `args` and the company as profile. It then reports the outcome to `POST /v1/device-commands/{id}/result`. `app_subscribers` in `StatusView` counts subscribers with any handle.

## CLI

```
mm login [ADDRESS] [--no-browser]
mm status [--json]
mm companies [--json]
mm doctor [--company SLUG] [--json]
mm sync [--company SLUG] [--json]
mm map [--company SLUG] PROJECT FOLDER | --remove PROJECT | --base FOLDER
mm onboard [--company SLUG] [--json] [--yes] [--scan-root DIR ...] | --undo PLAN_ID
mm onboard approve PLAN_ID
mm rotate COMPANY
mm accounts [--json]
mm switch ACCOUNT
mm logout [ADDRESS]
mm home [ADDRESS|none]
mm
mm work [TASK | --network] [--company SLUG] [--json]
mm hive [--company SLUG] [--json]
mm approve [ID] [--no] [--company SLUG]
mm approve setup [--company SLUG]
mm daemon
mm stop
mm version
```

- `mm doctor` reads the local state. `mm sync` requests a sync first and adds a `sync` result. `--company` filters the report, not the sync. Both return a state and next action (exit 0 for `personal` or `ready`, 2 for a valid not-ready report). A `ready` company needs a running daemon, an enrolled device and a live `sse` stream. See [node/README.md](../node/README.md) for the JSON fields. The local connection is not proof of another person's presence or a message delivery.
- With several servers `mm`, `mm status`, `mm companies` and `mm integrations` say which one each thing belongs to. With one, they say nothing about it.
- `mm onboard` goes on without the companies of a server that does not answer, and lists them in `unavailable`.
- When a daemon owns the root, the CLI uses its local API.
- `mm` alone, `mm work`, `mm hive` and `mm approve` open one screen in a terminal, each at its page ([mm-app.md](design/mm-app.md)). It stays open, asks again every 5 seconds, and says what is wrong when the daemon or a server does not answer. Piped, each prints once; `mm` prints one line with the account and the next step.
- `mm work` needs the daemon and a company server with `GET /person/work`. `--network` starts at the network.
- `mm approve` in a terminal opens what waits for the person, in the first company that has something; piped, it prints it. With an id it asks for their fingerprint or password on a Mac and approves ([teams.md](design/teams.md#approvals)). `--no` declines.
- Otherwise the CLI runs the engine in-process under the root lock. In that mode `mm companies` also syncs.
- `mm onboard` scans home to depth four and the configured `scan_roots` recursively, subject to the scan limits. On Windows, home is `%USERPROFILE%` and `AppData` and `OneDrive*` under it are skipped. Repeat `--scan-root DIR` to replace the device-wide list. Cross-volume pairs are displayed but cannot move; a locked Windows move fails without stopping the others. The command prints each proposed move before asking once: `y` applies matches and listed moves, `k` maps in place, and `n` declines. Append listed `company/project` IDs to `y` or `k` to opt into those clones. `--yes` accepts the displayed matches and moves without cloning; `--json` writes just the plan to stdout.
- `mm onboard approve PLAN_ID` is for a plan an agent proposed through the `mm onboard` MCP tool. It needs a running daemon and a terminal, asks the user to confirm, and prints a token that lets an agent apply that plan once within 10 minutes.
- The [onboarding contract](project-onboarding.md#2-mm-onboard-mm--local-api) defines `OnboardPlan`, apply, and undo. An unapplied plan is held by the current mm process; completed applies and rename journals are persisted locally.

## Decisions

1. **Local API over loopback HTTP, with the token in a 0600 file.** It needs one code path on all three OSes, and Electron can call it with `fetch`. A Unix socket or named pipe would need per-OS client code in the App.
2. **No dependencies outside the standard library.** Windows Credential Manager uses `syscall.NewLazyDLL`. The macOS Keychain uses `/usr/bin/security`, not cgo, so every target cross-compiles with `CGO_ENABLED=0`.
   - Trade-off: a Keychain item created by `security` trusts that tool. Another process of the same user that runs `security` can read it without a prompt. A cgo Security-framework build would bind items to the mm binary.
3. **The file layout follows the code, not the short form in the brief.** The Agent reads `<root>/accounts/<account>/companies/<slug>.json` and selects the account with `active.json` (contract §6, `profile.ts`). `~/.config/megamind/companies/<slug>.json` is not read.
4. **`MEGAMIND_HOME` replaces `~/.config/megamind`.** It does not replace `~`. All mm state lives under it, and the persona's Agent gets the matching `HOME`.
5. **Headless fallback runs `pi --mode rpc`.** A detached host keeps its stdin open, the Agent binds the command through `MEGAMIND_SPAWN_COMMAND`, and it receives the inbox item over its hub connection.
6. **An App subscriber claims device commands explicitly** with `?handle=inbox_open` and `?handle=operator`. Watchers such as the CLI or debugging tools never stop the headless fallback.
7. **A hub 401 or 403 removes the company files at once.** The account's list is still the authority for enrolling again.
8. **An account switch revokes devices.** Contract §6 lists "sign-out or account switch" together: the old account's devices are self-revoked and its files deleted. `mm` keeps everything else of the old account (session, companies, prefs, folder map), so switching back needs no sign-in, but it enrolls new devices.
9. **A test-only trust root.** A build with `-tags testing` reads `MEGAMIND_TEST_CA` (a PEM file) and adds it to the system roots for every HTTPS call. It prints a warning to stderr. `node/build.sh` builds without the tag, so release binaries ignore the variable; `MM_TAGS=testing node/build.sh` writes the test variant to `node/dist-testing/`.

## Gaps found

- **Fixed: the hub had no `POST <api>/devices/self/revoke`.** The path fell through to `/devices/{id}/revoke` with `id=self`, which needs a browser login and answers `401`. `server/` now implements the route. It answers `200 {"revoked": true}`, also for an already revoked device, and `401` only for an unknown bearer.
  - `mm` still treats a `401` as final only when `GET /me/device-prefs` also refuses the bearer. A hub that runs an older build keeps the revocation pending, and `mm status` shows it in `pending_revocations`.

## Tests

- `cd node && GOTOOLCHAIN=go1.26.3 go test ./...` (`./race.sh ./...` with the race detector) runs unit tests against an in-memory server (`internal/fake`), plus the vault, file, OIDC and local API tests.
- `MM_TEST_NATIVE_VAULT=1` also runs the OS store test, under a throwaway namespace.
- `go test -tags testing ./...` also runs the `MEGAMIND_TEST_CA` test. The default build has a test that the hook is absent.
- `node/build.sh` builds `dist/darwin-arm64/mm`, `dist/windows-amd64/mm.exe`, `dist/linux-amd64/mm` and `dist/linux-arm64/mm`.
- `e2e/directory/mm.sh` runs `mm` against the real server with two companies. It covers login, companies, registration, the files written, the Agent `profile.ts` reading them, `inbox_open` headless and through the App, the CompanyView endpoints, an operator `open` queued with the hub's `start_session` (to an App subscriber with `handle=operator`, then headless, then by `project_id`, then refused with `cwd_not_registered`), an account switch to the founder and back (folder map kept, founder device revoked), removal (files gone and bearer refused in under 10 s), logout, and `POST /v1/shutdown`. It builds `mm` with `-tags testing` and trusts the harness CA through `MEGAMIND_TEST_CA`.
- `e2e/directory/acceptance.sh` has a second, independent server that one of the two people adds to her mm, and a third of her own without a company, the home: both companies at once, each server away in turn, and leaving one.
- `e2e/directory/upgrade.sh` starts a real mm 0.5.0 on the day its site becomes two servers.
