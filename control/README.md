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
instead; `MAIL_TRANSPORT=smtp` (default) keeps SMTP and Mailpit for tests and dev. The frontend terminates HTTPS and passes the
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
