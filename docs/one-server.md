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

Not done yet, on purpose: folding `broker/` in; mm updating from the server it
is signed in to (it still asks our domain, `node/internal/update/manifest.go`);
one computer signed in to several servers at once (mm keeps one address);
simplifying `mm`; Space roles.

## Shape

```
                  one process
  browser ─┐   ┌──────────────────────────────────────────────┐
  mm ──────┼──▶│ internal/account   accounts, login, members,  │
  Duet ────┘   │                    invites, personal sessions │──▶ data/server.db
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
  processes, and a proxy for the Duet's single connection.
- **One database with a company column.** The Duet's view would be easy, but a
  missed filter would leak one company to another, and a company could not be
  backed up, moved or deleted as a file.
- **One company per server.** Then our cloud is N servers plus something in
  front that knows accounts, which is `control/` again.

**The Duet's one connection.** The server holds the accounts and every company
in the same process. One token for an account can list that person's companies
and call each `Company` directly, next to the personal sessions. No hub links,
no fan-out over HTTP. That is the next step; until then `broker/` keeps
working through the same public routes it uses today.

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
`/mm/<version>/<file>` to its team, signed out, at its own address. The release
files come from a folder the operator fills (`docs/mm-releases.md`). With files
there, the installers name only that server: they download from it and leave mm
pointed at it. Without files, they are the official ones. The installers check
our signature either way.

## What each part of `control/` became

### Routes

| Route in `control/` | Now | Why |
|---|---|---|
| `GET /health` | merged into `GET /api/health` | The server already had one. |
| `GET /login`, `POST /login/send`, `POST /login/verify` | moved | The one login. |
| `POST /logout`, `POST /logout-all` | moved | |
| `GET /.well-known/openid-configuration`, `/jwks.json`, `GET/POST /authorize`, `POST /token` | moved | How `mm` and the Duet sign in. The `hub-<slug>` clients are gone: there are no hubs to sign in to. |
| `GET /api/me`, `GET /api/me/companies` | moved | `sync_state` is gone: there is nothing to wait for. |
| `POST /api/hubs/{slug}/exchange-assertion` | replaced by `POST /api/me/companies/{slug}/devices` | One call registers a computer. The old pair is in `compat.go`. |
| `/api/companies/{slug}/members…`, `/invites…`, `/api/invites/{code}/accept` | moved | |
| `POST /api/companies/{slug}/external`, `GET …/jobs/{id}` | replaced by `megamind company add` | They registered a second service. |
| `DELETE /api/companies/{slug}` | moved, answers at once | No remote hub to wait for. Files stay on disk for the operator. |
| `/companies/{slug}` and its member and invite forms, `/invites/{code}`, `/app/invites/{id}`, `/app` | moved | |
| `POST /companies/{slug}/members/{account}/sync` | deleted | Retried a push that no longer exists. |
| `/companies/{slug}/legacy-links…` | deleted | Reviewed links between a hub user and a site account. See "Moving the pilots". |
| `/api/me/personal…` (devices, commands, events, Duet link) | moved | |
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
| `MEGAMIND_TENANT`, `API_PREFIX`, `DOMAIN`, `PUBLIC_URL`, `APP_URL` | deleted | The slug and name come from `server.db`, the address from `MEGAMIND_URL`. |

A setting can still differ per company: `<COMPANY>_GITHUB_TOKEN` wins over
`MEGAMIND_GITHUB_TOKEN`.

## Old clients

`server/internal/account/compat.go` holds every route kept only for old
clients.

| Route | Who needs it | Delete when |
|---|---|---|
| `POST /api/hubs/{slug}/exchange-assertion` | mm up to 0.5.0, registering a computer | No request with `Megamind-Mm-Version` below the first release of this server, or without the header, for 30 days after the pilots move. |
| `POST /api/{slug}/devices/exchange` | the same | the same |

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

## Moving the pilots (design only)

Today: one site database and two hub databases (`arca`, `omni`).

1. Stop the three services. Copy the databases.
2. Site → `server.db`: copy the tables marked "same columns", and `accounts`,
   `companies` (the active ones) and `memberships`. Where a person signed in to
   a hub with a password, copy its bcrypt hash from the hub's `users` to
   `passwords`. Refresh tokens keep working,
   so nobody signs in again. Unsent invite e-mails must be reissued, because
   their links came from the old key; links already sent keep working.
3. Each hub's data directory → `data/companies/<slug>/`. The new migrations run
   when the company opens.
4. People. `mm_members` in each hub already says which hub user belongs to which
   account, including the pairs that came from `DIRECTORY_LINKS`. That row is
   the link; the new server uses it as it is, so those people keep their user,
   messages and devices. Before the first start, a check lists:
   - memberships without a row whose e-mail matches a hub user: the operator
     confirms each pair, and the check adds the row. `SetMember` refuses to
     guess and reports the conflict;
   - hub users with no account: they lose access, and their messages stay.
5. Computers. Credentials are in the hub database and move with it. mm takes the
   new address from `/api/me/companies` and keeps its credential.
6. Addresses. The old hub names point at the new server. Paths stay the same
   (`/api/arca`, `/api/omni`).
7. The Duet. Its hub links name the old hub address, so each person reconnects
   once, or the move rewrites the address in `mm_oauth_*` and `mm_devices`.

Going back: start the old services on the untouched originals.
