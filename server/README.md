# Megamind server

One program, `megamind`. It holds the accounts and any number of companies,
each in a database file of its own. The design is in
[docs/one-server.md](../docs/one-server.md); how to host it is in
[deploy/selfhost](../deploy/selfhost/README.md). [MAP.md](MAP.md) describes the
company API in detail.

```sh
go build -o megamind ./cmd/megamind     # Go 1.26 (GOTOOLCHAIN=go1.26.3)
MEGAMIND_URL=https://megamind.acme.com ./megamind serve
```

| Command | What it does |
|---|---|
| `megamind serve` | Runs the server. |
| `megamind company add <slug> --name "Acme" --owner ana@acme.com` | Creates a company and prints a sign-in link for its owner. |
| `megamind login-link <email>` | Prints a sign-in link for a person. One use, 15 minutes. |
| `megamind admin <slug> [--listen 127.0.0.1:8091]` | Opens the database of a company in the browser until Ctrl-C: records, logs, backups. Here the operator makes a person read-only (`users.role`) or sets their GitHub login (`users.github_login`). |
| `megamind backup` | Makes a backup now and prints its file. |
| `megamind rotate-key` | Replaces the server's secret. Restart afterwards. Nobody is signed out. |
| `megamind smoke token\|room\|revoke <slug> [email]` | For a check in production (`e2e/prod-matrix.sh`): a connector token of 15 minutes, its private room, and the end of those tokens. |
| `megamind health [url]` | Exit 0 if the server answers. |

They work while the server runs. The server never serves the database page.

## Data

`MEGAMIND_DATA` (`./data`, only for the server's user):

```
server.key                 the server's secret, made at the first start
server.key.previous        the one before the last rotate-key
server.db                  accounts, sign-in, companies, members, invites, personal sessions
companies/<slug>/data.db   one company; its files are in storage/, its log in auxiliary.db
backups/                   one file a day
mm/                        mm releases this server offers (docs/mm-releases.md)
```

**Backups.** Once a day, and at the first start, the server writes the whole
folder except `mm/` to `backups/megamind-<time>.tar.gz`, and checks the copy of
each database. It keeps the last seven days. A failure is in the log as `BACKUP
FAILED`; the server tries again in an hour and deletes nothing. `megamind
backup` makes one now, for example before an update.

A backup has the server's secret and everybody's messages, so keep it private.
By default it is on the same disk as the data: **copy it to another machine, or
point `MEGAMIND_BACKUPS` to another disk.**

To go back, stop the server and extract one into an empty data folder that
belongs to the server's user: `tar -xzf megamind-<time>.tar.gz -C data`.

## Settings

From the environment. Nothing but `MEGAMIND_URL` is needed.

| Server | |
|---|---|
| `MEGAMIND_URL` | Public address, `https://megamind.acme.com`. |
| `MEGAMIND_DATA`, `MEGAMIND_LISTEN` | See above; `127.0.0.1:8090`, or `https` for ports 443 and 80 with its own certificate. |
| `MEGAMIND_TRUSTED_PROXY_CIDRS` | Addresses of the proxy that does https. Forwarded addresses of anybody else are ignored. Default: this computer, when listening on it. |
| `SMTP_HOST`, `SMTP_PORT`, `SMTP_FROM`, `SMTP_USER`, `SMTP_PASSWORD` or `SMTP_PASSWORD_FILE` | E-mail. Port 465 is TLS, any other needs STARTTLS. |
| `MAIL_TRANSPORT=resend_api`, `RESEND_API_KEY_FILE`, `RESEND_WEBHOOK_SECRET_FILE` | E-mail through Resend instead, and its delivery reports at `/webhooks/resend`. |
| `MEGAMIND_MAIL_CAPTURE=1` | Allows a test mail server (Mailpit) on a public address. |
| `DISABLE_PASSWORD_AUTH=true` | No passwords: only codes and links. |
| `MEGAMIND_BACKUPS` | Folder of the daily backups, if not `$MEGAMIND_DATA/backups`; `off` for none. |
| `MEGAMIND_MM_RELEASES` | Folder with the mm releases, if not `$MEGAMIND_DATA/mm`. |
| `MEGAMIND_MM_MIN_VERSION` | Older mm updates itself at once. |
| `MEGAMIND_OAUTH_REDIRECT_ALLOWLIST` | Personal agents (`/mcp`) connect from any https address or local program, after the person approves on a page that names the domain. Set this to allow only these addresses, separated by commas (`http://localhost:*` for local programs). It is also the default of the companies' own connectors, below. |
| `MEGAMIND_MCP_URL`, `MEGAMIND_PERSONAL_MCP_URL` | The address of the personal agents and the one of the Mac and WhatsApp, if not `/mcp` and `/pessoal/mcp` here. |
| `MEGAMIND_VMS_JSON`, `MEGAMIND_VM_OPERATORS_JSON`, `MEGAMIND_OWNERS_SYNC_HOOKS_JSON`, `MEGAMIND_MAC_JSON`, `MEGAMIND_WHATSAPP_JSON` | Optional tools of the personal agents (`docs/MACHINES.md`). Each can be a file: `MEGAMIND_VMS_FILE` instead of `MEGAMIND_VMS_JSON`. |
| `GITHUB_APP_ID`, `_SLUG`, `_CLIENT_ID`, `_PRIVATE_KEY_FILE`, `_CLIENT_SECRET_FILE`, `GITHUB_WEBHOOK_SECRET_FILE` | The GitHub App behind "Conectar GitHub". All six, or the button is hidden. |
| `ONBOARDING_HOOK_COMPANY`, `_URL`, `_SECRET_FILE` | Tells another system about the invitations of one company, below. |

Secret files must be private (0600).

A company reads `MEGAMIND_<KEY>`, and first `<SLUG>_<KEY>` (`ACME_GITHUB_TOKEN`;
`-` becomes `_`). Use the second form for secrets when a server has more than
one company.

| Company | |
|---|---|
| `PROJECTS_FILE`, `PROJECTS_URL`, `PROJECTS_TOKEN` | A `projects.json` to fill a new company with. An owner can read it again (`POST /api/<slug>/projects/sync`) while the company has no project of its own. |
| `GITHUB_ORG`, `GITHUB_TOKEN` | Roles in the GitHub organization, maintainers and `STATUS.md` of the projects. |
| `GITHUB_APP_ID`, `GITHUB_INSTALLATION_ID`, `GITHUB_PRIVATE_KEY_FILE`, `GITHUB_WEBHOOK_SECRET` | A GitHub App of the company's own, without "Conectar GitHub". |
| `OAUTH_REDIRECT_ALLOWLIST` | Callback addresses of connectors that sign in to one company at `/api/<slug>/mcp`. Default: Claude's. |
| `SPACE_SESSIONS=1` | Space sessions (`docs/space-sessions.md`). |
| `OWNERS_READ_SESSIONS=1` | The owners of the company read each other's conversations (`read_session`, view `transcript`), without controlling them. Not hidden sessions, nor those of a project that is private to one person. |
| `OPS_V1=1` | The page of the company's machines (`docs/PROJECTS-OPS.md`). |
| `VM_MEMBERS=1` | Every active member may operate those machines. Without it, only the owners of the GitHub organization and the people of `MEGAMIND_VM_OPERATORS_JSON`. |
| `SSH_HOST`, `SSH_GRANTS`, `SSH_GRANT_SECONDS`, `OWNERS_SYNC_TOKEN`, `OWNERS_SYNC_SNAPSHOT_TTL` | SSH access (`docs/access-grants.md`, MAP.md). |
| `DESKTOP_UPDATES_DIR`, `DESKTOP_PUBLISH_TOKEN` | The update feed of the older desktop app. |
| `MCP_SERVER_NAME` | The MCP name, if not `<slug>-megamind`. |

`<COMPANY>_SKILLS_DIR` adds a folder with skills of a company, before `skills/` in its data, where `mm skills publish` puts them; there is none for all of them. `MEGAMIND_SECRET_VALUES` adds values that messages may
never contain.

### Onboarding webhook

Events: `invite.created`, `invite.accepted`, `email.delivered`, `email.failed`.
Only opaque ids leave the server:

```json
{"id":"…","type":"invite.accepted","company":"acme","invite_id":"…","created_at":1800000000}
```

Check `Megamind-Timestamp`, then compare `Megamind-Signature` with `v1=` and the
hex HMAC-SHA256 of `timestamp + "." + body`. Deduplicate by `id`. Network
errors, 408, 429 and 5xx are tried again with 5, 10, 20, 40, 80 and 160 seconds
in between. The address must be public https, without a query. An owner sees the
last 20 deliveries on the company page.

## Test

```sh
GOTOOLCHAIN=go1.26.3 go test -tags testing ./...   # Go 1.27 breaks PocketBase
bash ../contract/run.sh                            # MCP and HTTP contract
../e2e/directory/acceptance.sh                     # a team with only this server
```

This server started as a fork of Beszel (MIT, see `LICENSE`).
