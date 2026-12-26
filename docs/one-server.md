# One server

Megamind is one program, `megamind`, built from `server/`. Running it is all a
team needs to host Megamind. Our cloud runs the same program.

Three things stay separate:

1. **The server** (`server/`): accounts, login, members, invites, messages,
   sessions, projects, the MCP endpoints.
2. **`mm`** (`node/`): the program on each computer. It signs in to a server by
   its address: `mm login https://megamind.acme.com`. Another address adds that
   server's companies to the same account.
3. **Our website** (`website/`): marketing, guide, Desktop downloads. Static
   files. The product never needs it.

mm updates from the project's GitHub releases (`docs/mm-releases.md`).

Not done yet, on purpose: simplifying `mm`; Space roles.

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

## Old clients

The server has no route for them. mm 0.5.0 signs in only to our old site, and it
updates itself from there before it signs in to a company's server; until then
it goes on with the computers it already registered. The first Desktop
(Electron) opened a hub's own web pages and read PocketBase collections with a
person's token: it does not work here.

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
  extension gets the plain tool `skills`. An owner publishes with
  `mm skills publish`. See `skills-over-mcp.md`.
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

### Limits

| What | Limit |
|---|---|
| Registration of a client | 20 per address a minute; 200 waiting (Mac and WhatsApp 20), the oldest leaves, one hour |
| Consent | 15 minutes; 20 open per client, 900 in total (Mac and WhatsApp 124), 30 per signed-in browser |
| Consent for the Mac and WhatsApp | 10 a minute per address and per client |
| Code | 2 minutes, one use, PKCE S256 |
| Tokens | access 1 hour; refresh 90 days from the last use, one renewal every 10 s; using one twice ends the connection |
| Calls at once | 4 per connection, 32 in total; a merged read counts once |
| A merged read | answers without a company that takes more than 50 s |
| An answer | 16,000 characters, except the merged inbox: giving a page counts as reading it, so it is never cut |
| Events | 8 streams per connection (`subscriptions/listen` counts), 200 events per read, 7 days |
| Webhooks | 20 per connection, 5 attempts, 24 h; 1 h of failures suspends |
| Commands on machines | 2 per target, 4 per person, 20 a minute, 60 to 600 s, 64 KiB (file 256 KiB) |
| WhatsApp | 10 a minute and 100 an hour per destination, 40 s |
| A request | 512 KiB |
