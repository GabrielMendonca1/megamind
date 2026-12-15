# T5.1: Local directory acceptance

Run `e2e/directory/run.sh` from the repository root. It needs Python 3.9+,
OpenSSL 3+ (Ed25519), Bash, and Go with `GOTOOLCHAIN=go1.26.3`. No Docker, external
services, real accounts, or credentials are required. Expect a pass/fail table
and a nonzero exit if an assertion fails.

The runner builds and launches the real control plane, broker, and three Beszel hubs
(`arca-test`, `omni-test`, `lumen`). Each process has its own random loopback
listener and temporary storage; the runner stops the processes and removes
its private files at exit. It runs the shipped SMTP mailer against a local
STARTTLS sink, completes desktop PKCE and browser OIDC over HTTPS, then emulates
Electron and Pi at their HTTP boundaries. The site itself verifies and syncs
members to the hubs; no fixture answers on their behalf. ARCA deliberately uses
a nondefault API prefix. Negative sync probes use the local Ed25519 test key. The GitHub App points to a
loopback inventory fixture via a build overlay; the hub verifies the signed
repository webhook and writes the catalog. P2 hides the normalized project and
checks that it does not trigger a new auto-open.

Production control rejects all loopback origins (§3.2). An isolated Go build
overlay substitutes a **loopback-only** outbound address policy for that test
binary, and both builds use a temporary TLS trust root. No source files, system
trust settings, or production checks are changed by the overlay. The runner
uses existing `server/internal/site/dist`, or overlays the reliability checkout's
`dist` (`MM_E2E_SITE_DIST` can override the source). If no assets are available,
it overlays a private `.keep` into the embed path: this HTTP test exercises the
hub OIDC callback and resulting PocketBase token, not the SPA. No runner creates
or deletes a shared `dist` directory.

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
  routing, spawn binding, and member revocation. P4 first proves zero hub calls,
  then gets Lumen on the same site login. No app UI, real Windows filesystem,
  external VM, direct SSH, or Claude client is launched.
- P3 links ARCA to the real broker through OAuth. The broker uses the real hub
  membership checks and removal event stream. The loopback SSH fixture reuses
  the broker's test SSH helper with pinned keys and runs only fixed test
  payloads, without sudo. It drains the shell output locally before forwarding
  it: closing the SSH lease must not also give the fixture's Bash a broken pipe
  while it reports the killed child. The runner waits for a nonempty exit
  marker and checks ARCA execution, Omni isolation, actual foreground process
  death, and refusal of new execs within 10 seconds of removal.
- Within 10 seconds of P3's removal, the open SSE stream closes, device bearer
  requests and SSE reconnects are refused with HTTP 401 or 403, and the hub MCP
  OAuth refresh returns HTTP 400 `invalid_grant` (contract §4.4, RFC 6749 §5.2).
  After a higher-revision rejoin, a new device works and the old device bearer
  and refresh token remain invalid.

## mm client daemon

`e2e/directory/mm.sh` reuses this harness. It runs the control plane and the `arca-test` and `lumen` hubs (no broker), and drives the real `node/` binary `mm`. It builds `mm` with the same temporary TLS root overlay, and `MEGAMIND_VAULT=file` keeps the OS keychain untouched.

It covers the following:

- `mm login` through the site's desktop PKCE and the `mm` loopback;
- exchange on both hubs, and Agent files that are byte-exact and 0600;
- device prefs without paths;
- a person posting to a shared catalog space on the non-default API prefix, with a local SSE hint, conversation preview and exclusive history cursor (`MM_E2E_CHAT_ONLY=1 bash e2e/directory/mm.sh` stops after this check);
- Space sessions v1 with the hub flag on: two Spaces of one project, `space` launch hints (linked, none, rejected), `space_work` replace/clear, `space_work_list`, `GET /spaces/{id}` sessions and exact `members[].agents`, guest refusal, and `mm mcp` refusing another session (`MM_E2E_SPACE_ONLY=1` stops after this check; `MM_E2E_SPACE_HOLD=1` keeps the fixture up and prints `MEGAMIND_HOME`, company, project, cwd and Space ids for an external client driver);
- the Agent's own `extensions/megamind/profile.ts` loading those files, when `MEGAMIND_E2E_AGENT_DIR` (default `/Users/biel/Projects/agent`) exists;
- `inbox_open` v2 to a headless Agent and to an App subscriber of the local API, with the hub results checked;
- removal, where the files are gone and the bearer is refused in under 10 s;
- logout.

Logout revokes the device through `devices/self/revoke` (contract §6): the bearer is refused afterwards, no revocation stays pending, and a repeated self-revoke still answers `200 {"revoked": true}`.
