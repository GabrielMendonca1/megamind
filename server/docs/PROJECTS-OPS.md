# Projects and company ops

For a company with machines, set `<COMPANY>_BROKER_SERVICE_TOKEN` on the server
to a random credential of its own and put the same value in the broker's
`BROKER_HUB_SERVICE_TOKENS_JSON` map. `MEGAMIND_BROKER_OPS_URL` is the broker's
base URL that exposes `/service/<company>/vms`. Only the broker's local
`BROKER_VMS_JSON` controls targets, host pins and signing keys. `label` is
optional; it defaults to the VM id.

With `MEGAMIND_OPS_V1=1`, active members can read `/ops`, replace its Markdown
with `PUT /ops/manual {"manual":"…"}`, and read `/ops/activity` (latest 100
entries). The VM and service routes use tenant-scoped bearer credentials, not
browser/device credentials. `broker/check` returns the membership, and
`X-Megamind-Directory-Enforced: true` when `VM_MEMBERS=1` lets every active
member operate the machines; `broker/events` sends `ready` after replay, then
heartbeats and removal events. The broker fails closed on missing live checks,
keeps its resume cursor and removal revisions in SQLite, and cancels enforced
executions on stream loss. Back up the broker DB along with the server.

A new company can start with a catalog: `<COMPANY>_PROJECTS_FILE` or
`<COMPANY>_PROJECTS_URL`, read by itself while the company has no
project. Later an owner can read it again with `POST /projects/sync`, which makes
the list equal to the file and is refused once the company has projects of its
own: "Conectar GitHub" on the company page
adds the repositories of the organization, and any member can add one.

Without "Conectar GitHub", a company can have a GitHub App of its own:
`<COMPANY>_GITHUB_APP_ID`, `_GITHUB_INSTALLATION_ID`, `_GITHUB_ORG`,
`_GITHUB_WEBHOOK_SECRET` and `_GITHUB_PRIVATE_KEY_FILE`. Send its repository
webhooks to `/api/<company>/github/webhook`. Complete inventories also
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
