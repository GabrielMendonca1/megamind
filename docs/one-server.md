# One server

Megamind is one program, `megamind`, built from `server/`. Running it is all a
team needs to host Megamind. Our cloud runs the same program.

Three things stay separate:

1. **The server** (`server/`): accounts, login, members, invites, messages,
   sessions, projects, the MCP endpoints.
2. **`mm`** (`node/`): the program on each computer. It signs in to a server by
   its address: `mm login https://megamind.acme.com`.
3. **Our website** (`website/`): marketing, guide, downloads. Static files. The
   product never needs it.

Not done yet, on purpose: folding `broker/` in, moving mm updates off our
domain, simplifying `mm`, Space roles.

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

- `/api/<company>/…` goes to that company. Everything else is the server.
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

## First owner, with or without e-mail

```
megamind company add acme --name "Acme" --owner ana@acme.com
```

creates the company and the owner's account, and prints a one-time sign-in link
(15 minutes, one use, opened with a button so a link scanner cannot spend it).
It works while the server runs. `megamind login-link <email>` prints another
one for any person, which is how a server without SMTP signs people in. With
SMTP or Resend configured, people sign in with a code sent by e-mail.

Only someone with a shell on the server can create a company.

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
| `POST /api/companies/{slug}/external`, `GET …/jobs/{id}` | deleted | They registered a second service. `megamind company add` creates a company. |
| `DELETE /api/companies/{slug}` | moved, answers at once | No remote hub to wait for. Files stay on disk for the operator. |
| `/companies/{slug}` and its member and invite forms, `/invites/{code}`, `/app/invites/{id}`, `/app` | moved | |
| `POST /companies/{slug}/members/{account}/sync` | deleted | Retried a push that no longer exists. |
| `/companies/{slug}/legacy-links…` | deleted | Reviewed links between a hub user and a site account. See "Moving the pilots". |
| `/api/me/personal…` (devices, commands, events, Duet link) | moved | |
| `/companies/{slug}/github/…`, `/github/oauth/callback`, `/github/setup`, `/github/webhook` | moved | The company asks the server for a token when it needs one, instead of receiving pushes. |
| `POST /webhooks/resend` | moved | Delivery status of invite e-mails. |
| `GET /` when signed out | redirects to `/login` | The poster is marketing. |
| `GET /docs`, `/baixar`, `/robots.txt`, `/sitemap.xml` | website | |
| `/baixar/{mode}/megamind.{sh,ps1}`, `/baixar/instalador/…` | website | |
| `/install.sh`, `/install.ps1`, `/mm/latest`, `/mm/{version}/{file}` | website | |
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
| `onboarding_events` | deleted, see below |
| new `login_links` | one-time sign-in links |

### Features

| Feature | Now | Why |
|---|---|---|
| Accounts, e-mail codes, attempt and rate limits | moved | |
| Two signing keys, retired keys directory | deleted | One generated `server.key`. ID tokens are checked once, seconds after they are issued. |
| `CONTROL_FOUNDERS`, limit of three companies | deleted | Only the operator creates companies. |
| Invite e-mail queue with bounded retries | moved | |
| SMTP and Resend transports, refusal of capture servers on a public address | moved | |
| `CONTROL_REQUIRE_PRODUCTION_SMTP` | deleted | The default already refuses capture servers on a public address. |
| Outbound onboarding webhook (`ONBOARDING_HOOK_*`) | deleted | Optional, one company per instance, and not set in our production. |
| Member push, reconcile, clock-skew retry, registration, replacement, deregistration | deleted | One process. |
| SSRF guard for hub addresses | deleted with the only code that called user-given addresses | |
| Personal area | moved | |
| GitHub connection | moved | |
| Setup scripts, native installers, mm and desktop downloads | website | |

## What the server's own login became

| Before (hub) | Now | Why |
|---|---|---|
| Password login, forgot and reset password pages | deleted | People have one login. |
| Hub e-mail code login (`auth_email_code.go`) | deleted | `control/`'s was stricter (10 tries per code, limits per e-mail and per address). |
| Hub as a client of the site (`auth_oidc.go`) | deleted | Same process. |
| Browser session as a token in `localStorage` | the `__Host-mm_session` cookie | One session for every page. |
| PocketBase's own API (`/api/collections`, `/api/realtime`, `/_/` admin) | not served | It was a second way in, guarded by a separate set of hooks. Users come from memberships, settings from the environment. |
| Device code enrollment | kept | Used by clients without a browser. Approval page: `/companies/<slug>/devices`. |
| MCP OAuth for connectors | kept, per company | |
| `MEGAMIND_ACCOUNT_LOGIN`, `MEMBER_GATE`, `DIRECTORY_*`, `REGISTRATION_*`, `DEVICE_PREFS`, `INBOX_OPEN_V2`, `PROJECTS_V1` | deleted | Each was a step of the move to the site, or implied by it. All are on. |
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

## The website

`website/` is a small Go program that writes a folder of static files:

```
go run . -site https://megamind.example -mm /srv/mm -app /srv/app -out dist
```

It renders the pages and setup scripts, checks every download against its
manifest, and links the release files into place. `website/Caddyfile` serves
the folder and holds the headers and the one redirect. Publishing a release is:
copy the files, run the command, done. A download that fails its check is left
out, as before.

On our domain the website and the cloud server share one address, because
released mm and desktop apps already look there. Caddy sends the website's
paths to the folder and everything else to the server. Self-hosted servers have
no website.

## Moving the pilots (design only)

Today: one site database and two hub databases (`arca`, `omni`).

1. Stop the three services. Copy the databases.
2. Site → `server.db`: copy the tables marked "same columns", and `accounts`,
   `companies` (the active ones) and `memberships`. Refresh tokens keep working,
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
