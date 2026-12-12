# Megamind Self-Host Kit (5-Minute Setup)

Run your own complete Megamind instance (**Control Plane + Company Hub + Caddy automatic HTTPS**) on a single small VPS (~100 MB RAM, SQLite WAL) with 100% parity with Megamind Cloud.

## Prerequisites
- A Linux VPS with Docker + Docker Compose v2 and `openssl`.
- Two DNS `A`/`AAAA` records pointing to the server:
  - `megamind.yourcompany.com` (Control Plane / login / OIDC)
  - `hub.yourcompany.com` (Company Hub / Spaces / Chat / MCP)
- An SMTP server or Resend API key for 6-digit login codes.

## Production Setup

```sh
cd deploy/selfhost
cp .env.example .env
# Edit CONTROL_DOMAIN, CONTROL_ISSUER, HUB_DOMAIN, HUB_ORIGIN, COMPANY_SLUG, CONTROL_FOUNDERS, SMTP_*
$EDITOR .env

chmod +x bootstrap.sh
./bootstrap.sh
```

`bootstrap.sh` automatically:
1. Generates separate Ed25519 keys (`keys/oidc.pem` and `keys/sync.pem`).
2. Derives `MEGAMIND_DIRECTORY_KEY` and fills it into `.env`.
3. Builds and starts `control`, `hub`, and `caddy` (automatic Let's Encrypt TLS).

Then complete the 2-step hub binding printed at the end of `bootstrap.sh`:
1. Sign in once at `https://megamind.yourcompany.com/login` with your founder email.
2. Run the printed `docker compose exec control control company add ...` command, write the returned `MEGAMIND_REGISTRATION_SECRET` into `secrets/registration-secret`, and run `docker compose restart hub`.

Connect your machine:
```sh
mm login --site https://megamind.yourcompany.com
```

> Self-hosted sites automatically show their own `/install.sh` and `mm login --site <issuer>` command on `/login`, using official signed `mm` binaries — no custom release signing key needed.

## Local Smoke Test (No Domain / No SMTP Required)

```sh
cd deploy/selfhost
./bootstrap.sh --dev
```

This starts `control`, `hub`, `caddy` (on `8080`/`8443` with Caddy's local CA), and `mailpit` (web inbox on `http://127.0.0.1:8025`).

## Backups & Upgrades

- **Data lives in two Docker volumes:** `control_data` (`/data/control.db`) and `hub_data` (`/beszel_data/data.db`).
- Always back up SQLite databases using `sqlite3 <db> ".backup <dest>"` (never raw `cp` while running) or replicate continuously with Litestream (see `deploy/cloud/replication/`).
- To upgrade, pull the latest release and run `docker compose up -d --build`.
