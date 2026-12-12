# Company hub kit

One container image runs every company hub. A company differs only in its parameters, secrets and data. This file defines the kit. ARCA and Omni end on it.

## 1. Parts

| Part | Same for every company? | Where |
|---|---|---|
| Image `megamind-hub:<version>`: the hub and its web UI | yes | registry, then `docker load` on the VM |
| `compose.yaml` | yes | `/opt/megamind-hub/compose.yaml` |
| `company.env` (parameters, no secrets) | no | `/opt/megamind-hub/company.env` (0644) |
| `secrets/` | no | `/opt/megamind-hub/secrets/` (0700, files 0600) |
| Data: SQLite and uploads | no | volume `megamind-hub_data` |
| Ingress | yes | the company's existing Caddy, or the kit's optional Caddy service |

The broker is not part of the kit. It stays one shared service that knows each company's VMs (§9.2 of the contract).

## 2. Parameters (`company.env`)

| Group | Keys |
|---|---|
| Identity | `MEGAMIND_TENANT` (slug), `MEGAMIND_NAME`, `MEGAMIND_DOMAIN` |
| Site link | `MEGAMIND_SITE_ISSUER`, `MEGAMIND_DIRECTORY_KEY` (site's public key) |
| GitHub | `MEGAMIND_GITHUB_ORG`, `MEGAMIND_GITHUB_APP_ID`, `MEGAMIND_GITHUB_INSTALLATION_ID` |
| Broker | `MEGAMIND_BROKER_OPS_URL` |
| SSH (legacy) | `MEGAMIND_SSH_HOST` |
| Features | `MEGAMIND_ACCOUNT_LOGIN`, `MEGAMIND_MEMBER_GATE`, `MEGAMIND_DEVICE_PREFS`, `MEGAMIND_INBOX_OPEN_V2`, `MEGAMIND_PROJECTS_V1`, `MEGAMIND_OPS_V1`, `MEGAMIND_DIRECTORY_CUTOVER` |

**Feature defaults.**
- A new company gets every feature on, and no cutover, because it has no legacy users.
- ARCA and Omni keep every feature off. They turn them on step by step during T5.3.

## 3. Secrets (`secrets/`)

| File | Comes from |
|---|---|
| `registration_secret` | the site, once, when the founder reserves the company |
| `github_app.pem`, `github_webhook_secret` | the company's GitHub App |
| `broker_service_token` | generated on the VM and given to the broker |
| `pb_encryption_key` | generated on the VM |

The kit reads secrets only through `*_FILE` variables. Secrets never go in `company.env`, and never in chat.

## 4. Lifecycle

1. **Reserve.** The founder runs `control company add <slug> <origin>`. The site reserves the slot and shows `company.env` and the registration secret once.
2. **Install.** On the company VM:
   - put `compose.yaml`, `company.env` and `secrets/` in `/opt/megamind-hub`;
   - run `docker compose up -d`.
3. **Ingress.** Add one Caddy block, `<domain> → 127.0.0.1:<port>`, and one DNS A record.
4. **Verify.** The site runs the §3.2 handshake. The company becomes `active` and shows up in `/me/companies`.
5. **Update.** Change the image tag and run `docker compose up -d`.
   - The rollback guard refuses an image older than the directory latch.
   - A backup runs before every update.
6. **Backup.** Every day, a timer copies the SQLite file with `.backup` to `/opt/megamind-hub/backups`, and keeps 14 copies.
7. **Remove.** Follow §3.3 of the contract: export, then stop.

## 5. Health

- `GET /api/health` returns the tenant, the version, whether the directory latch is set, and the time of the last site sync.
- The site polls each hub every 5 min. It marks a hub `unreachable` after 3 misses.

## 6. Rollout

- **Lumen** was a test hub on `megamind-cloud`; it has been removed. `megamind-cloud` runs only the site and ingress.
- **ARCA and Omni** move to the kit in T5.3.
  - The image is the same.
  - Their existing data volume is mounted as `megamind-hub_data`.
  - Their current `.env` values move into `company.env` and `secrets/`.
  - This needs Gabriel's OK.
