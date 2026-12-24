# One server

Megamind is one program, `megamind`, built from `server/`. Running it is all a
team needs to host Megamind. Our cloud runs the same program.

Three things stay separate:

1. **The server** (`server/`): accounts, login, members, invites, messages,
   sessions, projects, the MCP endpoints.
2. **`mm`** (`node/`): the program on each computer. It signs in to a server by
   its address: `mm login https://megamind.acme.com`.
3. **Our website** (`website/`): marketing, guide, Desktop downloads. Static
   files. The product never needs it.

mm updates from the project's GitHub releases (`docs/mm-releases.md`).

Not done yet, on purpose: one computer signed in to several servers at once (mm
keeps one address); simplifying `mm`; Space roles.

## Shape

```
                  one process
  browser ─┐   ┌──────────────────────────────────────────────┐
  mm ──────┼──▶│ internal/account   accounts, login, members,  │
  agents ──┘   │                    invites, personal sessions │──▶ data/server.db
               │        │ direct Go calls                      │
               │        ▼                                      │
               │ internal/megamind  one Company per company:   │──▶ data/companies/acme/data.db
               │                    messages, sessions, …      │──▶ data/companies/beta/data.db
               └──────────────────────────────────────────────┘
```

- `/api/<company>/…` and `/companies/<company>/devices` go to that company.
  Everything else is the server.
- `data/server.key` is a random secret made at the first start. Sign-in code
  hashes, invite links and the ID token key are derived from it. Nobody
  generates keys by hand. Back up the whole `data/` directory together.

## Companies per server

**Choice: a server has accounts plus any number of companies. Accounts live in
`server.db`. Each company is its own PocketBase app with its own directory.**

The question was whether PocketBase can run several databases in one process.
A spike (12 fresh companies in one test process, race detector on, Go 1.26.3,
PocketBase 0.36.8) showed:

| Question | Result |
|---|---|
| Hooks | Per app. A user created in company 0 fired company 0's hook only. |
| Migrations | The list is global, the run is per app. All 12 migrated on their own. |
| Data | A user of company 0 does not exist in company 1. |
| Cron | Per app. Stopping company 1's cron left company 0's running. |
| Shutdown | No goroutine left after closing all 12. |
| Reopen one | 0.17 s while the others kept answering. |
| Memory | About 0.5 MB of heap each. |

PocketBase has no global that gets in the way. Our own code had: the company
name came from the process environment (`Tenant()`), and a few package
variables held one company's state. They now live in the company.

Rejected:

- **One process per company behind a supervisor.** Keeps today's code, but
  brings back everything this work removes: ports, a signed protocol between
  processes, and a proxy for an agent's single connection.
- **One database with a company column.** An agent's view would be easy, but a
  missed filter would leak one company to another, and a company could not be
  backed up, moved or deleted as a file.
- **One company per server.** Then our cloud is N servers plus something in
  front that knows accounts, which is `control/` again.

**One address for a person's agents.** The server holds the accounts and every company
in the same process. One token for an account can list that person's companies
and call each `Company` directly, next to the personal sessions. See "Personal agents".

### Keeping the two files in step

The membership is written in `server.db`. The company needs a local user row
(messages and devices point at it), so the server calls `Company.SetMember` in
the same request.

- Order: open the `server.db` transaction, check, write, call the company,
  commit. If the company call fails, nothing is committed and the person sees
  the error. There is no queue, no revision protocol and no retry job.
- A crash between the two writes is repaired when the company is next opened:
  the server hands it every membership again. `SetMember` does nothing when
  nothing changed.
- Signing out everywhere commits first and then revokes devices, so no session
  can approve a device in between. The account keeps the time of the sign-out,
  and opening a company revokes devices older than it.
- Lock order is always `server.db`, then the company. A company only ever reads
  `server.db`.
- The operator's page (`megamind admin`) writes to a company's file from another
  process. Transactions take the write lock when they begin, so both wait for
  their turn.

## Signing in, with or without e-mail

```
megamind company add acme --name "Acme" --owner ana@acme.com
```

creates the company and the owner's account, and prints a one-time sign-in link
(15 minutes, one use, opened with a button so a link scanner cannot spend it).
It works while the server runs. `megamind login-link <email>` prints another
one for any person.

After that a person signs in with:

- **a code by e-mail**, when SMTP or Resend is configured;
- **a password**, if they set one on their account page. It is optional and is
  how people come back to a server without e-mail. There is no reset page:
  whoever forgot it signs in with a code or a link and sets another;
- **a link** from the operator.

Only someone with a shell on the server can create a company.

## Installing `mm`

A server offers `/install.sh`, `/install.ps1`, `/mm/latest` and
`/mm/<version>/<file>` to its team, signed out, at its own address. The installers leave mm pointed at that server.
They download from the project's GitHub releases, or only from the server when
the operator put a release in its folder. They check the signature either way.
mm updates itself from GitHub in both cases (`docs/mm-releases.md`).

## What each part of `control/` became

### Routes

| Route in `control/` | Now | Why |
|---|---|---|
| `GET /health` | merged into `GET /api/health` | The server already had one. |
| `GET /login`, `POST /login/send`, `POST /login/verify` | moved | The one login. |
| `POST /logout`, `POST /logout-all` | moved | |
| `GET /.well-known/openid-configuration`, `/jwks.json`, `GET/POST /authorize`, `POST /token` | moved | How `mm` and personal agents sign in. The `hub-<slug>` clients are gone: there are no hubs to sign in to. |
| `GET /api/me`, `GET /api/me/companies` | moved | `sync_state` is gone: there is nothing to wait for. |
| `POST /api/hubs/{slug}/exchange-assertion` | replaced by `POST /api/me/companies/{slug}/devices` | One call registers a computer. The old pair is in `compat.go`. |
| `/api/companies/{slug}/members…`, `/invites…`, `/api/invites/{code}/accept` | moved | |
| `POST /api/companies/{slug}/external`, `GET …/jobs/{id}` | replaced by `megamind company add` | They registered a second service. |
| `DELETE /api/companies/{slug}` | moved, answers at once | No remote hub to wait for. Files stay on disk for the operator. |
| `/companies/{slug}` and its member and invite forms, `/invites/{code}`, `/app/invites/{id}`, `/app` | moved | |
| `POST /companies/{slug}/members/{account}/sync` | deleted | Retried a push that no longer exists. |
| `/companies/{slug}/legacy-links…` | deleted | Reviewed links between a hub user and a site account. See "Moving the pilots". |
| `/api/me/personal…` (devices, commands) | moved | |
| `/companies/{slug}/github/…`, `/github/oauth/callback`, `/github/setup`, `/github/webhook` | moved | The company asks the server for a token when it needs one, instead of receiving pushes. |
| `POST /webhooks/resend` | moved | Delivery status of invite e-mails. |
| `GET /` when signed out | redirects to `/login` | The poster is marketing. |
| `/install.sh`, `/install.ps1`, `/mm/latest`, `/mm/{version}/{file}` | moved | A team installs mm from its own server. |
| `GET /docs`, `/baixar`, `/robots.txt`, `/sitemap.xml` | website | |
| `/baixar/{mode}/megamind.{sh,ps1}`, `/baixar/instalador/…` | website | |
| `/app-releases/…` | website | |

### Tables

| Table | Now |
|---|---|
| `accounts` | `server.db`, plus `signed_out_at` |
| `companies` | `server.db`: slug, name, state. Origin, prefix, secret, generation, health are gone. |
| `memberships` | `server.db`, without `rev` |
| `invites`, `login_codes`, `login_attempts`, `login_limits`, `browser_sessions`, `auth_codes`, `authorize_consents`, `families`, `refresh_tokens`, `access_tokens` | `server.db`, same columns |
| `mail_receipts`, `mail_outbox`, `mail_events` | `server.db`, same columns |
| `personal_devices`, `personal_sessions`, `personal_commands`, `personal_events`, `personal_events_meta` | `server.db`, same columns |
| `company_github`, `github_states`, `github_attempts`, `github_webhook_deliveries` | `server.db` |
| `github_revisions` | merged into `github_attempts`: a finished or cancelled attempt ends older ones |
| `github_refresh` | deleted: tokens are fetched when needed |
| `jobs`, `deliveries`, `logout_clock`, `hub_replacements`, `account_sessions` | deleted: queues and clocks of the push protocol |
| `legacy_link_reviews`, `legacy_link_audit` | deleted |
| `onboarding_events` | `server.db`, same columns |
| new `login_links`, `passwords` | one-time sign-in links; optional passwords (bcrypt) |
| new `old_mm_assertions` | belongs to `compat.go`, goes with it |

### Features

| Feature | Now | Why |
|---|---|---|
| Accounts, e-mail codes, attempt and rate limits | moved | |
| Two signing keys, retired keys directory, rotation by hand | one generated `server.key`; `megamind rotate-key` | The second key signed pushes to hubs. The old public key stays published for 7 days, as before. |
| `CONTROL_FOUNDERS`, limit of three companies | replaced by `megamind company add` | Only the operator creates companies. |
| Invite e-mail queue with bounded retries | moved | |
| SMTP and Resend transports, refusal of capture servers on a public address | moved | |
| `CONTROL_REQUIRE_PRODUCTION_SMTP` | deleted | The default already refuses capture servers on a public address. |
| Outbound onboarding webhook (`ONBOARDING_HOOK_*`) | moved | Same settings, events and signature. |
| Member push, reconcile, clock-skew retry, registration, replacement, deregistration | deleted | One process. |
| SSRF guard for hub addresses | kept for the webhook | Nobody gives the server an address any more, except the operator. |
| Personal area | moved | |
| GitHub connection | moved | |
| mm installers and releases | moved | |
| Setup scripts, native installers, Desktop downloads | website | They install the Desktop and the Agent too, which are not part of the server. |

## What the server's own login became

| Before (hub) | Now | Why |
|---|---|---|
| Password login | moved to the account | One login for every company. |
| Forgot and reset password pages | replaced: sign in with a code or a link, then set another | Both proved the same thing, control of the mailbox. |
| Hub e-mail code login (`auth_email_code.go`) | merged with `control/`'s | `control/`'s was stricter (10 tries per code, limits per e-mail and per address). |
| Hub as a client of the site (`auth_oidc.go`) | deleted | Same process. |
| Browser session as a token in `localStorage` | the `__Host-mm_session` cookie | One session for every page. |
| Pages `/devices` and `/devices/approve` | `/companies/<slug>/devices` | Same content: computers, their sessions, codes. A link may carry `?code=`. |
| PocketBase's admin page (`/_/`) | `megamind admin <slug>`, on the server's own computer | It was already blocked on the public proxy. Here the operator edits records (a read-only member, a GitHub login), reads logs and makes backups. The password lasts as long as the command. |
| PocketBase's API for members (`/api/collections`, `/api/realtime`) | not served | Only the hub's own pages used it. It was a second way in, guarded by a separate set of hooks. |
| Commands `superuser`, `health --url`, `megamind smoke-room`, `oauth-smoke`, `oauth-smoke-revoke` | `megamind admin`, `health`, `smoke` | |
| Commands `megamind link`, `remove-legacy`, `enforce-directory` | gone with the move they served | See "Moving the pilots". |
| Import of a project catalog, every 5 minutes and by `POST /projects/sync` | fills a new company by itself; after that an owner calls `POST /projects/sync` | It replaces the whole list, so it refuses once the company connected GitHub or added a project. It was off with `PROJECTS_V1` (both pilots and self-hosting). |
| Device code enrollment | kept | Used by clients without a browser. Approval page: `/companies/<slug>/devices`. |
| MCP OAuth for connectors | kept, per company | |
| `MEGAMIND_ACCOUNT_LOGIN`, `MEMBER_GATE`, `DIRECTORY_*`, `REGISTRATION_*`, `DEVICE_PREFS`, `INBOX_OPEN_V2`, `PROJECTS_V1` | deleted | Each was a step of the move to the site, or implied by it. All are on. |
| The latch that made every member an operator of the company's machines | `VM_MEMBERS=1` | The latch also turned on the member check, which is now always on. This part widens who can log in to a machine, so the operator chooses. Off in both pilots. |
| `MEGAMIND_TENANT`, `API_PREFIX`, `DOMAIN`, `APP_URL` | deleted | The slug and name come from `server.db`, the address from `MEGAMIND_URL`. |
| `<COMPANY>_PUBLIC_URL` | kept, for a company that had an address of its own | Its computers and connectors registered at that address. |

A setting can still differ per company: `<COMPANY>_GITHUB_TOKEN` wins over
`MEGAMIND_GITHUB_TOKEN`.

## Old clients

`server/internal/account/compat.go` holds every route kept only for old
clients.

| Route | Who needs it | Delete when |
|---|---|---|
| `POST /api/hubs/{slug}/exchange-assertion` | mm up to 0.5.0, registering a computer | No request with `Megamind-Mm-Version` below the first release of this server, or without the header, for 30 days after the pilots move. |
| `POST /api/{slug}/devices/exchange` | the same | the same |
| `GET`, `DELETE /api/me/personal/duet` | `mm integrations` up to 0.5.0, which knows one agent: Claude's | the same |

Why keep them: when the pilots move, partners still run mm 0.5.0. An mm that is
already registered keeps its credential, but one that signs in again, or joins
a second company, needs these before it has updated itself.

The new mm registers only through the new route. It must not be published to
partners before the pilots run this server.

What an old client cannot do here: open a hub's own web pages by their old
address (`/`, `/devices`, `/devices/approve` of the hub), or read PocketBase
collections with a person's token. mm 0.5.0 and the current Desktop do neither;
the first Desktop (Electron) did both.

## The website

`website/` is a small Go program that writes a folder of static files:

```
go run . -site https://megamind.example -app /srv/app -out dist
```

It renders the pages and setup scripts, checks every Desktop download against
its manifest, and copies the release files into place. `website/Caddyfile`
serves the folder and holds the headers and the one redirect. Publishing a
Desktop release is: copy the files, run the command, done. A download that
fails its check is left out, as before.

On our domain the website and the cloud server share one address, because
released mm and Desktop apps already look there. Caddy sends the website's
paths to the folder and everything else, with mm's installers and releases, to
the server. A self-hosted server has no website; a team that wants the setup
scripts and Desktop downloads at its own address can publish one with `-site`.

## Personal agents

A person's own assistants (Claude's Duet, Muse, Dots, or any program that speaks
MCP with OAuth) reach everything that person has on a server through one
address: `https://megamind.acme.com/mcp`. Nothing extra runs, and the operator
sets nothing.

Through it an agent has: the tools of every company of the person, their
personal sessions, the companies' skills (`<slug>-ops` and any other), and MCP
Events. What it sends to the owner's own sessions reads as written by the owner.
To other people it says which agent of the owner sent it. It controls the
owner's own sessions and Spaces, never anybody else's.

### Connecting

1. The agent finds everything by the standards: the address answers 401 with its
   metadata (RFC 9728), which names the server's OAuth (RFC 8414). It registers
   itself (`POST /register`, RFC 7591) and opens `/authorize`.
2. The person signs in as always and decides on a page: a box for each company,
   one for companies they join later, one for the personal sessions, and, not
   marked, one for the companies' machines if they may operate them.
3. The agent exchanges the code at `/token`.

**Anybody can register, with any name.** Before, only Claude's two addresses
could connect. The name proves nothing, so the protection is elsewhere:

| Attack | What stops it |
|---|---|
| Phishing: a program calls itself "Claude" | The page says the name is not verified, and shows in large type the registered domain that receives the access (`evil.example`, not `claude.ai.login.evil.example`) and the full address. Invisible and direction-changing characters are taken out of the name. It says to cancel if somebody sent the link. |
| Open redirect | The server never sends a browser to an agent's address without a click on that page. Every wrong request is a page here. |
| One client in the place of another | The address must be, character by character, one the client registered. A code works once, for the same client, address, PKCE proof and connector. Only `https`, or `http` on this computer with a port. No user, fragment or odd characters in the address, and never our own host. |
| An agent that talks to several servers is led to mix them up | The answer says which server it comes from (`iss`, RFC 9207), and a token names its one address (`resource`, RFC 8707). |
| Approval without the person | One-time consent tied to the browser session, same-origin form, 15 minutes, no framing. |
| A stolen refresh token | Each one works once. A second use ends the connection for both. |

What is left: a person who reads the page and still approves a stranger. The
operator can close that with `MEGAMIND_OAUTH_REDIRECT_ALLOWLIST`, the only
addresses agents may use (`http://localhost:*` allows programs on the person's
computer). It also stops the renewals of whoever is not on it.

### Each agent is its own connection

The account page and `mm integrations` list them: name, who receives the access,
when it connected, when it was last used, what it reaches. Ending one stops its
calls, waits, streams and commands at once and leaves the others. An agent that
signed in at a company's own address (`/api/<slug>/mcp`) is in the same list.
`mm integrations disconnect duet` ends the agent that receives its access at
Claude's domains.

Every call asks again: is the connection alive, does it include this company, is
the person an active member now. A connection ended on one company's computers
page stays out of that company until the person connects again. One left out of
use for 90 days ends by itself.

### Inside

- **A connection is a row of `families`**, like the sign-in of an mm, with a row
  of `agent_connections` that says what it may reach. Same code, refresh and
  access tables.
- **A company call is a Go call into the company's own MCP code.** On its first
  use in a company the connection gets a device row there (`source=oauth`) and an
  operator grant with the scope `owner`: the same two rows a connector signing in
  to that company alone gets. Everything after that (who may do what, labels,
  audit, limits, the author of a message) is the code every client goes through.
  There is no second set of permissions.
- **Personal sessions and events** are read by direct calls to the functions
  behind `/api/me/personal`.
- **Skills** are joined in one place, `Company.Skills`, with the company in the
  address (`skill://<company>/<skill>/…`). mm asks the server
  (`POST /api/me/skills`) instead of joining them itself. An agent without the
  extension gets the plain tool `skills`. See `skills-over-mcp.md`.
- **Opened by the owner.** When an agent opens a company session with a first
  message, the server tells the computer `owner_input` with the account. It works
  that out from the connection that made the command, never from anything the
  caller wrote. mm shows the message as the owner's only then. The stored command
  and message keep which connection made them.
- **Machines, Mac and WhatsApp** (`server/internal/remote`) are optional. Without
  their settings there is no tool, no page and no address.

### The other address: Mac and WhatsApp

`https://megamind.acme.com/pessoal/mcp` exists only when the operator configures
a Mac or a WhatsApp. It has its own OAuth issuer (`/pessoal/authorize`, `/token`,
`/register`), so a token of one address is refused by the other. Only the
accounts listed as owners can connect an agent there. Ending one does not end the
other.

### What each part of `broker/` became

| File | Now | Why |
|---|---|---|
| `main.go` | routes in `account/agents.go`; the rest deleted | One process already listens, limits, logs and shuts down. |
| `config.go` | `account/config.go`, `remote/config.go` | See the settings below. |
| `store.go` | tables in `account/schema.sql` and `remote/audit.go`; sealing deleted, except webhook secrets | No second service's tokens to keep. Schema upgrades of the old file are not needed: its data does not move. |
| `oauth.go` | `account/agents_oauth.go` | |
| `flow.go`, `page.go`, `web/` | the consent page of `/authorize` (`account/web/agents.html`) | No companies to sign in to one by one. |
| `hub.go`, `hub_limits.go` | `megamind/connection.go`; limits in `account/agents_mcp.go` | HTTP client, discovery, client registration, token refresh and cool-down served a second service. |
| `features.go` | `Company.Profile` | |
| `mcp.go`, `modern.go` | `account/agents_mcp.go` | |
| `tools.go` | `account/agents_tools.go` | |
| `account.go`, `account_spaces.go` | `account/agents_personal.go`; the link, its refresh, lease and rotation deleted | The person signs in once. |
| `events.go` | `account/agents_events.go` | |
| `webhook.go` | `account/agents_webhook.go`; its safe HTTP client merged with the one of the onboarding webhook | |
| `company_ops.go` | `account/agents_machines.go`; the event stream, outbox and service calls deleted | A removal cancels commands with a function call. |
| `remote_config.go`, `remote_tools.go`, `remote_audit.go`, `ssh_run.go`, `whatsapp*.go` | `remote/` | Same code. |
| `remote_security.go` | `account/agents_machines.go` | The live identity check is a query. |
| `Dockerfile`, `deploy/` | deleted | Nothing extra runs. |

| Tool | Now |
|---|---|
| The tools of the company catalog, with `empresa`, merged reads and one cursor | same names, arguments and descriptions |
| `claim_area`, `release_area`, `set_space_work` | still not offered: they belong to a session with a folder |
| `empresas`, `aguardar_evento` | same |
| `pessoal_sessoes`, `_ler`, `_enviar`, `_abrir`, `_fechar`, `pessoal_spaces`, `pessoal_space_criar`, `_renomear`, `_apagar`, `_visibilidade` | same |
| `vms`, `vm_status`, `vm_logs`, `vm_exec` | same, when the person marked them on the consent page |
| `mac_*`, `whatsapp_*` | same, on the separate address |
| new `skills` | the companies' skills, for agents without the extension |

| Route of the broker | Now |
|---|---|
| `/mcp`, `/pessoal/mcp` | same paths on the server |
| `/oauth/register`, `/oauth/authorize`, `/oauth/token` | `/register`, `/authorize`, `/token` (and under `/pessoal`). Clients find them by discovery. |
| `/.well-known/oauth-protected-resource…`, `/oauth-authorization-server…`, `/openid-configuration…` | same documents, for the new addresses |
| `/oauth/companies` | boxes on `/authorize` |
| `/oauth/hub-callback`, `/oauth/site-callback` | deleted: nobody signs in to a second service |
| `/healthz` | `/api/health`, with `audit_purge_errors_total` when it is not zero |
| `/service/{tenant}/vms` | direct call |
| `X-Megamind-Route` header | deleted: the path says which address it is |

| Route or setting kept only for it | Now |
|---|---|
| `/api/<slug>/broker/members`, `check`, `events`, `activity` | deleted, direct calls |
| MCP method `megamind/events` of a company | deleted, direct call to the same reader |
| `GET /api/me/personal/events` | deleted, same |
| `GET`, `DELETE /api/me/personal/duet` | `/api/me/agents`; the old pair is in `compat.go` for mm up to 0.5.0 |
| table `mm_directory_outbox` | dropped: it fed `broker/events` |
| OAuth client `megamind-broker`, `MEGAMIND_BROKER_REDIRECTS` | deleted |

| Table | Now |
|---|---|
| `clients`, `client_pending` | `agent_clients` |
| `grants`, `refreshed_grants` | `families`, `agent_connections` and `refresh_tokens.spent_at` |
| `codes`, `tokens` | `auth_codes`, `refresh_tokens`, `access_tokens`, hashed as before |
| `links`, `hub_clients`, `hub_refresh_backoff`, `account_links`, `account_refresh_lease` | deleted: tokens for other services |
| `webhook_subs`, `webhook_verified` | same |
| `ssh_audit` | same, by account and connection |
| `whatsapp_send_audit`, `whatsapp_destination_rate` | `whatsapp_audit`, `whatsapp_sends` |
| `vm_exec_audit`, `vm_activity_outbox` | the company's own append-only `mm_ops_exec_audit`, written before the command runs |
| `vm_event_cursor`, `vm_members_removed` | deleted: cursors of the stream |
| `vm_owners_sync` | `owners_sync` |
| the old `whatsapp_audit` | deleted: nothing wrote to it any more |

| Setting | Now |
|---|---|
| `BROKER_PUBLIC_URL` | `MEGAMIND_MCP_URL`, only if the address must not be `<MEGAMIND_URL>/mcp` |
| `BROKER_PERSONAL_PUBLIC_URL` | `MEGAMIND_PERSONAL_MCP_URL`, only if not `<MEGAMIND_URL>/pessoal/mcp` |
| `BROKER_REDIRECT_ALLOWLIST` (Claude's two by default), `BROKER_LOOPBACK_REDIRECTS=1` | nothing to set; to restrict, `MEGAMIND_OAUTH_REDIRECT_ALLOWLIST` |
| `BROKER_TRUSTED_PROXY_CIDR` | `MEGAMIND_TRUSTED_PROXY_CIDRS` |
| `BROKER_VMS_JSON`, `BROKER_VM_OPERATORS_JSON`, `BROKER_MAC_JSON`, `BROKER_WHATSAPP_JSON` (or `_FILE`) | the same names with `MEGAMIND_`. People are listed by the e-mail of their account: `owners` instead of `owner_ids` |
| `BROKER_OWNERS_SYNC_HOOKS_JSON` | `MEGAMIND_OWNERS_SYNC_HOOKS_JSON` |
| `BROKER_SITE_ISSUER`, `BROKER_PERSONAL_HUB`, `BROKER_COMPANIES_*`, `BROKER_HUB_SERVICE_TOKENS_JSON`, `BROKER_OPS_URL`, `BROKER_SERVICE_TOKEN` | deleted: addresses and passwords between services |
| `BROKER_ENCRYPTION_KEY`, `BROKER_DB`, `BROKER_LISTEN` | `server.key`, `server.db`, `MEGAMIND_LISTEN` |
| `BROKER_EVENTS_ONLY_TURN` | deleted: went back to the first version of the event list |
| `BROKER_WEBHOOK_ALLOW_PRIVATE` | deleted: tests inject the network |
| `BROKER_SSH_KEY_FILE` | deleted: it only produced an error |
| `MEGAMIND_DUET_CONNECTOR` of mm | deleted: mm asks the server it is signed in to |
| `MEGAMIND_SKILLS_DIR` | refused at the start: one folder for every company showed the notes of one to another. `<COMPANY>_SKILLS_DIR`, or `skills/` in the company's data |

| Limit | Now |
|---|---|
| Registration: 20 per address a minute; 200 (Mac and WhatsApp 20) waiting, oldest leaves, one hour | same |
| Consent: 15 minutes; 20 open per client; 900 (124) open in total | same |
| Consent: 30 open per address | 30 per signed-in browser: the page needs a sign-in now |
| Consent for the Mac and WhatsApp: 10 a minute per address and per client | same |
| Code: 2 minutes, one use, PKCE S256 | same |
| Access token 1 hour, refresh 90 days from the last use, one renewal every 10 s, reuse ends the connection | same |
| 4 calls at once per connection, 32 in total | same; a merged read counts once |
| Waits for upstream sign-in, identity and refresh slots, 8 s per company request, 4 MB per answer | deleted with the HTTP between services |
| A merged read answers without a company that takes more than 50 s | same |
| Answers of 16,000 characters | same, except the merged inbox: giving a page counts as reading it, so it is never cut |
| 8 event streams per connection, 200 events per read, 7 days | same, and `subscriptions/listen` counts as a stream (it had no limit) |
| Webhooks: 20 per connection, 5 attempts, 24 h, 1 h of failures suspends | same |
| Commands: 2 per target, 4 per person, 20 a minute, 60 to 600 s, 64 KiB (file 256 KiB) | same |
| WhatsApp: 10 a minute and 100 an hour per destination, 40 s | same |
| Request of 256 KiB | 512 KiB, as in a company: an upload piece of 256 KiB did not fit |

### The connectors people already have

They point at `https://mainframe.ogtecnologia.com.br/megamind/mcp` and
`/pessoal/mcp`. Those addresses stay.

- The proxy of that host sends `/megamind/mcp`, `/pessoal/mcp` and
  `/.well-known/oauth-protected-resource/…` to the server, unchanged.
- The server gets `MEGAMIND_MCP_URL` and `MEGAMIND_PERSONAL_MCP_URL` with those
  two addresses. It answers at their paths and announces them. Sign-in happens at
  the server's own address, which the discovery document names.
- **Each person reconnects once.** An old connection could be moved only by
  opening its sealed tokens, guessing the account behind each company link, and
  serving the old token address for good. And it would skip the question: an old
  connection covered the companies linked one by one, the new page also asks
  about the personal sessions and the machines. The client says it must
  reconnect; if the page says the registration is gone, remove the connector and
  add the same address again.

## Moving the pilots

Today: one site database and two hub databases (`arca`, `omni`). The tool that
builds the new data folder and its two rehearsals are in the operations
repository: they are for this one move. Rehearsed on copies of both hubs.

1. Stop the three services. Copy the databases.
2. Site → `server.db`: the tables marked "same columns", `accounts`, the active
   `companies` and their `memberships`. Sign-ins keep working. Unsent invite
   e-mails must be reissued, because their links came from the old key; links
   already sent keep working. Hub passwords are not copied: one hub's password
   would open every company of that account. People sign in with a code and may
   set a password.
3. Each hub's data directory → `data/companies/<slug>/`. The new migrations run
   when the company opens.
4. People. `mm_members` in each hub says which hub user belongs to which
   account; the new server uses that row as it is, so they keep their user,
   messages and computers. A member of the site without a row gets one when the
   hub has a user with the same proved e-mail. A hub user without an account is
   listed, and the operator decides: an account, or no access.
5. Addresses. The old hub names point at the new server, and
   `<COMPANY>_PUBLIC_URL` keeps the address each company had. mm registers a
   computer again when that address changes, and a connector's token is for one
   address, so without the setting every computer would become a new one.
6. Personal agents. Same addresses, and each person reconnects once: see "The
   connectors people already have". Machines, Mac and WhatsApp: copy the settings
   and write e-mails in place of the ids.

Going back: start the old services on the untouched originals, with the sign-ins
renewed since the move copied back; otherwise everybody has to sign in again.
Messages written after the move are not in the old databases.
