# Projects and company ops

Deploy hub and broker with the flags off. Before latching the directory, set
`MEGAMIND_BROKER_SERVICE_TOKEN` on each hub to a different random credential
and put the same per-tenant values in the broker's
`BROKER_HUB_SERVICE_TOKENS_JSON` map. The broker uses each company's configured
issuer and API prefix. Configure `MEGAMIND_BROKER_OPS_URL` on the hub with the
broker base URL that exposes `/service/<tenant>/vms` (including its public mount
if applicable). Only the broker's local `BROKER_VMS_JSON` controls targets, host
pins and signing keys. `label` is optional; it defaults to the VM id.

With `MEGAMIND_OPS_V1=1`, active members can read `/ops`, replace its Markdown
with `PUT /ops/manual {"manual":"…"}`, and read `/ops/activity` (latest 100
entries). The VM and service routes use tenant-scoped bearer credentials, not
browser/device credentials. `broker/check` returns the membership and includes
`X-Megamind-Directory-Enforced`; `broker/events` sends `ready` after replay, then
heartbeats and removal events. The broker fails closed on missing live checks,
keeps its resume cursor and removal revisions in SQLite, and cancels enforced
executions on stream loss. Back up the broker DB along with the hub DB. Do not
latch the directory until the corresponding broker service credential works.

Projects preserve the existing tenant's PocketBase catalog, keys, repo order,
and metadata in place. For a new database, provide the same tenant catalog via
`MEGAMIND_PROJECTS_FILE` or `MEGAMIND_PROJECTS_URL` before startup. The destructive
legacy importer stops when the directory is latched or `MEGAMIND_PROJECTS_V1=1`.
With the feature on, configure `MEGAMIND_GITHUB_APP_ID`,
`MEGAMIND_GITHUB_INSTALLATION_ID`, `MEGAMIND_GITHUB_ORG`,
`MEGAMIND_GITHUB_WEBHOOK_SECRET`, and `MEGAMIND_GITHUB_PRIVATE_KEY_FILE`. Send
repository webhooks to `<api_prefix>/github/webhook`. Complete inventories also
run at startup and every minute. An active member can add an installation repo
with `POST /projects {"repo_url":"https://github.com/owner/repo"}` or set manual
visibility with `PUT /projects/<id>/hidden {"hidden":true}`. Clearing the
manual hide cannot make a deleted repo available. A multi-repo project stays
visible while it still has at least one available repo.

## Direct SSH cutover

1. Inventory device provisioning (`ssh-provision.ts`) and the managed
   `authorized_keys` paths in `server/scripts/megamind-owners-sync.sh`.
2. Disable legacy provisioning on clients; do not provision new direct SSH
   users. Set `OWNERS_SYNC_DIRECTORY=1` on the reconciler to prevent fallback to
   GitHub if the directory becomes unavailable. This mode reconciles only
   existing managed users, sourcing keys from active directory members.
3. Until managed access is removed, set `BROKER_OWNERS_SYNC_HOOKS_JSON` to the
   tenant → absolute local executable path on the broker. Each hook must run
   owners-sync for that tenant's VM(s), return a nonzero exit status for an
   incomplete reconciliation, and take no request input. The broker persists
   and retries the trigger; review the owners-sync mass-revocation and zero-key
   guards with a dry run before making changes. Keep scheduled reconciliation.
4. Remove the managed direct SSH keys and verify the fallback accounts and the
   broker's pinned key access separately. Do not claim the broker's removal
   time for direct SSH before that step. Already-open direct SSH sessions and
   processes detached from the broker-supervised process group are excluded.
