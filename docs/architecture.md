# Megamind architecture: performance, organization, replication

The scale is at most 3 companies and about 15 people. That is small enough that every piece can be simple, and the system can still hit a high bar:
- no data loss beyond seconds;
- a restore in minutes;
- p99 latency under 100 ms on the hub;
- one way to build, ship and roll back every service.

Kubernetes, Postgres clusters and multi-region are out on purpose. At this size they would add failure modes without adding safety.

## 1. Shape

| Service | Instances | State | Failure impact |
|---|---|---|---|
| Site (control plane) | 1, on megamind-cloud | SQLite `control.db` | New logins and directory changes wait. Hubs keep working on the credentials they already issued. |
| Company hub (kit) | 1 per company, on the company VM | SQLite `data.db` plus uploads | Only that company is affected. |
| Broker | 1, on the Omni VM | SQLite | Duet and vm_exec wait. Hubs keep working. |
| App + Agent | 1 per computer | local files | Only that person is affected. |

**Rule: no synchronous cross-service dependency on the hot path.**
- A hub never calls the site to serve a request. It caches JWKS for 1 hour and serves the last good copy for up to 24 hours.
- Membership arrives as signed pushes, plus a reconcile every 10 min.
- The site being down never stops work in progress.

## 2. Performance

**SQLite on every service.**
- WAL mode, `synchronous=NORMAL`, `busy_timeout=5000`.
- One writer connection with a bounded queue, plus a pool of 4 readers.
- Every write runs in a transaction with a short request deadline.
- Hot tables get covering indexes, and a CI check runs `EXPLAIN QUERY PLAN` on the 20 most frequent queries.

**HTTP.**
- Caddy serves HTTP/2 and HTTP/3, with zstd/gzip, and static assets with immutable caching.
- SSE streams are fanned out in memory per hub, with one goroutine per stream and backpressure: a slow client is dropped, not buffered.

**Budgets, checked in CI with the e2e harness:**

| Measure | Budget |
|---|---|
| Hub p99 on `/mcp` tool calls | < 100 ms |
| `inbox_open` from queue to delivery | < 1 s |
| Removal to revoked everywhere | < 10 s |
| Site memory | < 64 MB |
| Hub memory | < 256 MB |

**Load test.** k6 runs locally against the e2e stack with 15 users and 50 sessions. It must hold the budgets at 10× the real load.

## 3. Replication and recovery

**Litestream** runs as a sidecar next to each SQLite service (site, every hub, broker).
- It streams the WAL to object storage, with one bucket prefix per service.
- RPO is about 1 s. Point-in-time restore works for 14 days.
- The replicas are encrypted at rest. The bucket key can write but cannot delete, and the bucket has object lock or versioning.
- Uploads and attachments sync to the same bucket with `rclone`, every 5 min.

**Restore drill.** Once a week, CI restores each replica into a scratch container. It runs `PRAGMA integrity_check` and the hub health check, and alerts on failure. A backup counts only when its restore has been tested.

**Disaster recovery for a VM:**
1. Run cloud-init on a fresh VM.
2. Run `litestream restore`.
3. Pull the same image digest.
4. Point DNS at the new VM.

The target is under 30 min. The runbook is in the kit, and the drill runs once a quarter.

**Keys.**
- The site signing keys and the hub secrets are backed up encrypted with age to the bucket, under a separate prefix.
- The age private key lives only in Gabriel's password manager, plus a sealed offline copy.

**Warm standby.** There is none now. If a hub ever needs an RTO under 5 min, add a second VM running `litestream restore -f` in follow mode, and fail over through DNS. Until then this is listed, not built.

## 4. Organization

**Monorepo layout** (megamind):
```
control/   site
server/    hub (PocketBase + Megamind)
broker/    broker
deploy/
  kit/     company hub kit: compose, company.env template, Caddy snippet, litestream.yml
  cloud/   megamind-cloud: site + ingress
e2e/       local stack + personas + k6
docs/      contract, kit, architecture
```

**Images.**
- There is one image per service: `megamind-site`, `megamind-hub`, `megamind-broker`.
- GitHub Actions builds them for amd64 and arm64.
- Each image gets an SBOM and is signed with cosign.
- Images are pushed to GHCR.
- Deploys pin the image digest, never a tag.
- VMs pull the image; they never build.

**Release pipeline.**
1. A PR runs unit tests, the e2e stack (21+ checks), k6 budgets and the security tests.
2. A merge to main builds and signs the images.
3. There is no staging hub since the test Lumen hub was removed (2026-12-08). The local e2e stack is the pre-production gate.
4. Promotion is one command per hub, with Gabriel's OK, and uses the same digest: ARCA first, then Omni.

**Config.** Each hub is fully described by:
- `company.env`;
- `secrets/`;
- the image digest.

These three are recorded in the site's company record. Drift checks compare the running digest and env hash with the record.

**Migrations.** Migrations are forward-only and idempotent. There is a pre-deploy backup snapshot and a rollback guard, and the directory latch blocks downgrades.

**Feature flags.** Flags are set per hub in `company.env`. They are turned on in order: ARCA, then Omni.

## 5. Observability

- Every service exposes `/metrics` in Prometheus format, on loopback. The metrics are:
  - request rate, errors and latency per route;
  - SSE stream count;
  - writer queue depth;
  - Litestream lag;
  - outbox age.
- Beszel, which already exists, scrapes the VMs. One small Prometheus plus Grafana collects the metrics. It does not run on megamind-cloud (1 vCPU / 2 GB, and it holds the control-plane keys); it runs on a separate monitoring host or as a managed service. Alerts go to the Megamind room of the founder.
- Logs are structured JSON with a request id. That id travels site → hub → broker in a `traceparent` header.
- Log retention is 14 days, rotated by Docker. Logs never contain tokens or codes.

**Alerts:**
- a hub is unreachable for 15 min;
- Litestream lag is over 60 s;
- outbox age is over 2 min;
- a restore drill fails;
- disk is over 80%;
- the TLS certificate expires in under 14 days.

## 6. Security baseline

The baseline comes from the audit of 2026-12-02:
- non-root containers with `cap_drop: ALL`, `no-new-privileges`, a read-only root filesystem and limits;
- secrets as 0600 files;
- an allowlist of public routes in Caddy, plus HSTS, CSP and no-store on credential responses;
- SSH by named admin only;
- an append-only audit trail of every vm_exec;
- signed images.

The residual risk is accepted: every active member has root on their company's VMs (D5).
