# T5.1: Local directory acceptance

Run `e2e/directory/run.sh` from the repository root. It needs Python 3.9+,
OpenSSL 3+, Bash, and Go with `GOTOOLCHAIN=go1.26.3`. No Docker, external
services, real accounts, or credentials are required. Expect a pass/fail table
and a nonzero exit if an assertion fails.

The runner builds and launches one real server with three companies
(`arca-test`, `omni-test`, `lumen`) on a random
loopback port behind a small TLS proxy, with temporary storage that it removes
at the end. It runs the server's real mailer against a local STARTTLS sink,
makes companies with the operator's command line, signs people in with codes
and links, and plays the desktop and Pi at their HTTP boundaries. The GitHub
App points to a loopback inventory. P2 hides the normalized project and checks
that it does not trigger a new auto-open. The two calls mm up to 0.5.0 makes to
register are exercised too.

A build-only overlay (`local.go`) gives the binaries the fixture's TLS root and
DNS. No source file, system trust setting or production check changes.

## The owner's acceptance test

`e2e/directory/acceptance.sh` is a team with only Megamind: one server with an
empty data folder, one command that makes the company and its owner, who signs
in without e-mail; a second person invited; mm installed on both computers by
the real installer; both signed in by the server's address; a message and a
question each way; two different personal agents of the owner, which speak as her,
read a skill, receive an event, and are disconnected one by one; a restart that
loses nothing; a second, independent server whose company one of them uses on the
same computer, with messages in both at once, each server away in turn, and leaving
it; an update of both; a member who leaves. Every request to another
machine is refused and written down, and one fails the test.

The team is of a fork: `github.py` changes `node/release/` in a copy, with a new
key, and answers as GitHub does for releases: `latest` redirects to the version,
and every file to a second host. mm refuses a bad signature, another binary, an
older version and a redirect to http from it. There is no mm for Linux, so on
Linux the build passes for a Mac's.

`e2e/directory/upgrade.sh` is the move of the pilots, for a person on a real mm
0.5.0. Before it, one site (the last server that spoke to 0.5.0) and two companies
at addresses of their own. Then the site answers 503 except for `/mm`, and each
company has today's server at its address, with a copy of the sign-ins. 0.5.0 goes
on, also after a restart, and updates itself from the site; the new mm is signed in
to both servers without a browser, on the same computers, though one was away at
that moment. Both old programs are built from their commits. It goes with the bridge
(`docs/mm-releases.md`).

`e2e/directory/results.sh` is a session opened with a task, across two computers of
one person: a question, a report, a kill, a reload, a close, a stop, a folder that is
gone, the server away while mm restarts, and the person's agent, which connects again.
It begins on the server that is live (`LIVE_SERVER`, built from its commit) and goes on
with this one on the same data, with mm 0.6.0 on either side. About 4 minutes.

`e2e/directory/board.sh` is the day the live server gets the company board. It starts
from that server (28cced1), with today's mm, 0.6.0 and 0.5.0 signed in, replaces it on the
same data, and checks that nothing is lost and that the board works for the three: one
taker, threads, answers, offers, a taker that vanishes, two companies apart. Then back to
the live server and forward again. About 3 minutes.

To verify two concurrent runs without masking either exit status:

```sh
./e2e/directory/run.sh >directory-1.log 2>&1 & first=$!
./e2e/directory/run.sh >directory-2.log 2>&1 & second=$!
first_status=0; wait "$first" || first_status=$?
second_status=0; wait "$second" || second_status=$?
test "$first_status" -eq 0 && test "$second_status" -eq 0
```

## Scope and revocation checks

- P1–P4 exercise directory visibility, invitations, bearer exchange, request
  routing, spawn binding, and member revocation. P4 first sees no company,
  then gets Lumen on the same login. No app UI, real Windows filesystem,
  external VM, direct SSH, or Claude client is launched.
- P3 connects a personal agent through OAuth, with the machines. The loopback SSH
  fixture reuses the test SSH helper of `server/internal/remote` with pinned keys and runs only fixed test
  payloads, without sudo. It drains the shell output locally before forwarding
  it: closing the SSH lease must not also give the fixture's Bash a broken pipe
  while it reports the killed child. The runner waits for a nonempty exit
  marker and checks ARCA execution, Omni isolation, actual foreground process
  death, and refusal of new execs within 10 seconds of removal.
- Within 10 seconds of P3's removal, the open SSE stream closes, device bearer
  requests and SSE reconnects are refused with HTTP 401 or 403, and the company's MCP
  OAuth refresh returns HTTP 400 `invalid_grant` (contract §4.4, RFC 6749 §5.2).
  After a higher-revision rejoin, a new device works and the old device bearer
  and refresh token remain invalid.

## mm client daemon

`e2e/directory/mm.sh` reuses this harness. It runs the server with `arca-test` and `lumen`, and drives the real `node/` binary `mm`. It builds `mm` with the same temporary TLS root overlay, and `MEGAMIND_VAULT=file` keeps the OS keychain untouched.

It covers the following:

- `mm login <address>` through the desktop PKCE and the `mm` loopback;
- registration in both companies, and Agent files that are byte-exact and 0600;
- device prefs without paths;
- a person posting to a shared catalog space, with a local SSE hint, conversation preview and exclusive history cursor (`MM_E2E_CHAT_ONLY=1 bash e2e/directory/mm.sh` stops after this check);
- Space sessions v1 with its flag on: two Spaces of one project, `space` launch hints (linked, none, rejected), `set_space_work` replace/clear, `read_space`, `GET /spaces/{id}` sessions and exact `members[].agents`, and `mm mcp` refusing another session (`MM_E2E_SPACE_ONLY=1` stops after this check; `MM_E2E_SPACE_HOLD=1` keeps the fixture up and prints `MEGAMIND_HOME`, company, project, cwd and Space ids for an external client driver);
- the Agent's own `extensions/megamind/profile.ts` loading those files, when `MEGAMIND_E2E_AGENT_DIR` (default `/Users/biel/Projects/agent`) exists;
- `inbox_open` v2 to a headless Agent and to an App subscriber of the local API, with the results checked;
- operator `open`, account switch, and removal, where the files are gone and the bearer is refused in under 10 s;
- logout.

Logout revokes the device through `devices/self/revoke` (contract §6): the bearer is refused afterwards, no revocation stays pending, and a repeated self-revoke still answers `200 {"revoked": true}`.

## Owner guarantees (G1–G6)

`e2e/directory/guarantees.sh` reuses this harness to pin what the owner needs
from Megamind, black box, offline: the real server with two companies
(`arca-test`, `lumen`) and three real `mm` daemons, one per person
(Alice, Bob, Carol; separate `HOME` and `MEGAMIND_HOME`), driven only through
`mm`'s local API and MCP, the MCP address of the personal agents and the company's HTTP.
`MM_G_ONLY=G1,G3` selects guarantees.

| Id | Guarantee |
|---|---|
| G1 | Local: session A → B on one machine arrives in B only, once; A gets the reply. |
| G2 | Cross-person: `@bob` with a project reaches one live Bob session of that project, once; the reply reaches the asking session. |
| G3 | Dead target: where items for an ended session go (thread reply, ask answer, session UUID with and without heir). |
| G4 | Isolation: Alice's personal sessions, another company's member, a readonly member. |
| G5 | Acting as me: Alice's agent sees her company and personal sessions, speaks as her, cannot touch Bob's. |
| G6 | Answering a question with a result takes one call. |

A product gap is reported as `XFAIL` with its file:line and does not fail
the run; any other broken check is `FAIL` (exit 1). Fixture-only operator
actions, written to the company's file: one member's role becomes `readonly`
(as with `megamind admin`), and an ended
session's `last_seen` goes back 2 h to stand for the 1 h resume window. Takes about
4 minutes.
