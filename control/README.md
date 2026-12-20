# Megamind control plane

The `control` binary is the email-code sign-in and OIDC issuer, company directory,
and durable sender for hub membership changes. This version registers **external
hubs only**; it does not provision cloud hubs or handle billing.

## Run locally

Use `GOTOOLCHAIN=go1.26.3 go test ./...`. For Compose, create two separate Ed25519
PKCS#8 PEM keys, readable by UID `10001` in the control container:

```sh
mkdir -p keys/retired
openssl genpkey -algorithm ED25519 -out keys/oidc.pem
openssl genpkey -algorithm ED25519 -out keys/sync.pem
```

Configure `CONTROL_DOMAIN`, `CONTROL_ISSUER` (the matching bare HTTPS origin),
`CONTROL_FOUNDERS` (comma-separated email allowlist), and `SMTP_HOST`, `SMTP_PORT`,
`SMTP_FROM`, `SMTP_USER` and `SMTP_PASSWORD` as applicable. SMTP uses implicit TLS
on port 465 and STARTTLS otherwise. Set `MAIL_TRANSPORT=resend_api` with
`RESEND_API_KEY_FILE` (0600) and `SMTP_FROM` to send through Resend's HTTPS API
instead; `MAIL_TRANSPORT=smtp` (default) keeps SMTP and Mailpit for tests and dev.
Capture services (Mailpit, MailHog and similar hostnames, loopback relays, port 1025,
or a non-official `RESEND_API_URL`) only boot when `CONTROL_ISSUER` is local
(`localhost`, `*.localhost`, `*.test`, `*.example`, `*.invalid`, loopback) or when
`CONTROL_MAIL_CAPTURE=1` declares a development site. With
`CONTROL_REQUIRE_PRODUCTION_SMTP=1` capture is always refused, and so is
`CONTROL_MAIL_CAPTURE=1`. The frontend terminates HTTPS and passes the
source IP over a private Unix socket. Keep that socket private; when listening on
TCP, control ignores forwarding headers. Run only one `control serve` worker per
SQLite database. Keep the DB and its backups private: pending registrations hold
the secret required for verifying the hub's response.

The site uses SQLite WAL mode, one writer connection, and a separate pool of up
to four read-only connections. Authorization checks that gate a write stay in
the writer transaction.

`docker compose up --build` starts the configured site; `/health` checks SQLite.
The supplied Caddyfile uses automatic HTTPS for the site hostname (`localhost`
uses Caddy's local CA). To use a pre-issued wildcard certificate, mount its files
in Caddy and configure Caddy's `tls <cert> <key>` directive with a cert covering the
site hostname. No wildcard routes or certificate issuance for cloud hubs are
needed for external-only registration.

Rotate the OIDC key by putting the old public key in `keys/retired/<retired-unix-time>.pem`
before replacing `oidc.pem` and restarting. Discovery continues to publish the
retired key for seven days. This does not rotate the independently pinned sync key.

## External hub lifecycle

1. Sign in to the site once as the allowlisted founder.
2. Reserve the company:
   ```sh
   docker compose exec control control company add arca https://mainframe.arcatech.com.br --founder founder@example.com --name ARCA
   ```
   `control hub add` is an alias. Pass `--api-prefix` for a nonstandard prefix.
   The directory API also accepts `POST /api/companies/<slug>/external` with
   `origin` and `api_prefix`. The registration secret is only returned on the
   first reservation (or when changing the origin or prefix).
3. Set the printed `MEGAMIND_DIRECTORY_*` and `MEGAMIND_REGISTRATION_SECRET`
   values on the hub, then restart the hub. Control polls the verification endpoint
   while pending and activates the client, directory listing and sync only after
   proof succeeds. Jobs can be queried via `GET /api/companies/<slug>/jobs/<job>`.
4. If the company page says **precisa vincular**, link the existing user on the hub
   per §4.3 of the directory contract. Then wait for reconciliation, or run
   `control company linked <slug> <account> --founder <email>` to requeue the PUT.
5. To deregister, an owner calls `DELETE /api/companies/<slug>` with
   `{"confirm":"<slug>"}`. Unconfirmed deregistrations still take a slot and
   retry. Upgrade the old hub to one that acknowledges deregistration before
   retiring it. A replacement also waits for the old hub's acknowledgement
   before verifying or publishing the new destination. The site does not treat
   an unreachable endpoint or an operator override as proof of revocation.

Upgrade control before the hub so newly issued device exchange assertions
include session and membership generations. The upgraded hub rejects older
unversioned assertions; request a fresh assertion if one was held across the
upgrade. The app/agent request shape and the hub exchange response are unchanged.


## Personal area

Each account has a personal area: the sessions of its computers that are not in
a company project. It is isolated per account; company hubs never see it.

- `mm` reports one snapshot per computer with `PUT /api/me/personal/devices/{device}`
  and takes commands with `GET /api/me/personal/devices/{device}/commands?wait=25`,
  answering each with `POST /api/me/personal/commands/{id}/result`.
- The owner's clients list with `GET /api/me/personal` and queue `read_inbox`, `send_message`,
  `start` or `stop` with `POST /api/me/personal/commands?wait=25` (result inline
  when it arrives in time, else `GET /api/me/personal/commands/{id}?wait=25`).
  Commands expire after 2 minutes in the queue; results are kept 10 minutes.
- `CONTROL_BROKER_REDIRECTS` (exact HTTPS callbacks, comma-separated) enables the
  `megamind-broker` OAuth client used by the Duet connector. Its tokens reach only
  the owner routes above, never the directory API or the computer side.

## GitHub App

To enable **Conectar GitHub** for company owners, set `GITHUB_APP_ID`,
`GITHUB_APP_SLUG`, `GITHUB_APP_CLIENT_ID`, `GITHUB_APP_PRIVATE_KEY_FILE`,
`GITHUB_APP_CLIENT_SECRET_FILE` and `GITHUB_WEBHOOK_SECRET_FILE`. For Compose,
use container paths (e.g. `/keys/github-app.pem`) and keep the files private
and readable by UID `10001`. If any variable is unset, the integration is hidden.

In the GitHub App settings, set the user authorization callback to
`<CONTROL_ISSUER>/github/oauth/callback`, the setup URL to
`<CONTROL_ISSUER>/github/setup`, and the webhook URL to
`<CONTROL_ISSUER>/github/webhook`. Use only the repository `metadata: read`
permission and subscribe to `installation`, `installation_repositories`, and
`repository`. The site pushes config and short-lived installation tokens to the
hub over the signed directory outbox; the hub never calls the site for tokens.

## Web onboarding and installers

- [Native setup delivery](native-downloads.md) is optional and pinned separately for macOS and Windows. The web page never treats the technical scripts as signed graphical installers.
- `/` is public until sign-in; `/app` requires a session. `/docs` and `/baixar` require no account. Server-rendered forms do not require JavaScript. The account page reports an **authorized client** based on a live refresh family, not local installation or agent presence.
- `/baixar/{completo,terminal,agente}/megamind.{ps1,sh}` serves Windows x64 / Apple Silicon setup assistants. `completo` adds desktop, `terminal` installs Agent and `mm`, `agente` skips `mm`. Desktop is offered only when the release files and installer are present. Standalone `/install.*` remains `mm` only. The installer must be run by the user; it does not bypass execution policies, sign in without consent or replace an existing account. First-time users still need an AI provider.
- The assistant checks existing launchers, and checks SHA-256 of each downloaded bootstrap before running it. Trust for the assistant itself comes from HTTPS. Agent bootstraps are pinned to one release: update `agentRelease` and both `bootstrapHash` values together after reviewing the published scripts. Keep the desktop manifest and versioned script in sync. A stale installer should be downloaded again if a hash changes. Self-hosted sites use the configured HTTPS issuer for `mm login --site`. The stock `mm` installer still gets signed releases from the managed release channel. An external network connection is required. Never put invite links or login data into installer URLs.
- Browser login uses a redirect after sending a code. Refreshing does not issue a second code. Resend is explicit; a failed resend restores the earlier challenge if still valid. Original verification and send budgets remain enforced. `Accept: application/json` keeps API error semantics.
- Invites and their queued email are committed together. `control serve` drains the queue (single worker per database; at most two invitation sends concurrently). No second service is needed. The queue stores no raw code. Changing the issuer or sync key before a queued invite is sent prevents its reconstruction; issue a new invite. SMTP may duplicate an email across a crash; Resend retries reuse an idempotency key. Never infer delivery from provider acceptance. Only owners see recent invitation and outbound webhook history. Emails, codes and provider payloads are not included in outgoing events.

### Optional delivery confirmation

For Resend use `MAIL_TRANSPORT=resend_api`, `SMTP_FROM`, `RESEND_API_KEY_FILE` and a **separate** `RESEND_WEBHOOK_SECRET_FILE` containing the `whsec_…` signing secret. All secret files must be regular files mode 0600 readable in the container, e.g. under `/keys`. Configure the provider to POST `email.delivered`, `email.delivery_delayed`, `email.bounced`, `email.failed`, `email.suppressed` to `<CONTROL_ISSUER>/webhooks/resend`. Without a signing secret the endpoint is absent. Keep clocks synchronized (5-minute tolerance). A valid event may arrive before the send response. Message hashes, not raw payloads, correlate the two. A late delayed event never downgrades confirmed delivery. Delivery means the destination server accepted the message, not that someone read it. Invitation email is sent by the worker with durable, bounded retries (`mail_outbox`: 8 attempts, 30 s doubling to 1 h, about 2 h in total) under one Idempotency-Key, so a restart resumes without a second message. Retries stop when the invitation is revoked, used or expired, or the inviter is no longer an owner. Refusals (400/422, SMTP 5xx to RCPT/DATA) are final; 429/5xx/network/401/403 are retried. Plain SMTP has no idempotency: after a lost final reply or a crash mid-send the receipt becomes `uncertain` and is never resent automatically. Login codes are never retried in the background. No changes to existing GitHub webhook configuration are required.

### Optional outbound onboarding webhook

To opt in for **one** organization on this instance, set all three variables together:

```
ONBOARDING_HOOK_COMPANY=example
ONBOARDING_HOOK_URL=https://hooks.example.org/megamind
ONBOARDING_HOOK_SECRET_FILE=/keys/onboarding-secret
```

Use an independent high-entropy secret (at least 32 bytes as text, 0600). HTTPS public targets only; no credentials, query parameters or redirects. Restart `control` to apply configuration. Defaults are off. The events `invite.created`, `invite.accepted`, `email.delivered`, `email.failed` cover invitations, never OTPs. Failures reported by the provider include bounces and suppression. Example body:

```json
{"id":"opaque-event-id","type":"invite.accepted","company":"example","invite_id":"opaque-invite-id","created_at":1800000000}
```

Validate `Megamind-Timestamp` (Unix seconds, reject stale requests), then compare `Megamind-Signature` in constant time to `v1=` + lowercase hex HMAC-SHA256 of `timestamp + "." + raw_request_body` using the trimmed secret. Deduplicate by event `id` (`Idempotency-Key`); delivery may be out of order. Return 2xx after durable acceptance. Network failures, 408, 429 and 5xx retry with 5, 10, 20, 40, 80 and 160 seconds of backoff. Changing destination does not forward old queued events to a new receiver. History expires after seven days. An owner can check the last 20 deliveries from the organization page.

### Before release

Run `go test -race ./...`, `go vet ./...`, `shellcheck web/setup/megamind.sh` and parse the Windows file with PowerShell. On clean Windows x64, then Mac Apple Silicon, test all modes, cancellation, rerun, existing account, delayed email and recovery. Measure bytes, interactive actions and elapsed time from invitation to the first reply, not just time to return the invite link. Verify Git/Agent, desktop launch, `mm status`, `mm companies` and a round trip between two separate machines. Do not clean up the old machine until migration has been checked.
