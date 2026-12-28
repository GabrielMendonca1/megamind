# CI critical path

Two minutes is a full-CI stretch target, not a timeout or a reason to skip tests.
This change covers `.github/workflows/ci.yml`, not the desktop smoke workflow.

## Events and trust

| Event | CI behavior | Server runners |
| --- | --- | --- |
| Push to `main` (including merges) or any tag | One run per push, no cancellation | Configured or hosted fallback |
| Other branch push, with or without a PR | No push run; open a PR to get checks | None |
| Same-repository PR, any base or path | Open, reopen and synchronize; supersede only the same PR | Configured or hosted fallback |
| Fork PR or missing head repository | Same PR checks, subject to GitHub approval | GitHub-hosted Ubuntu only |

Keep `main` in sync with the default branch if renamed. The PR tests GitHub's
merge ref rather than relying on a green branch push. No path filters or
`pull_request_target`. Permissions are read-only and checkout credentials are
not persisted. Module tests and the aggregate always run on hosted runners.
See [runner trust and prerequisites](ci-runners.md).

## Required checks

`check` now waits for six independent jobs plus the existing `go (node)`,
`go (website)` and `go (installer)` matrix. It runs even after dependency
failures and requires the exact expected jobs, all successful. Missing, skipped,
cancelled or failed dependencies cannot produce a green gate. Keep the `needs`
list and the sorted `jq` keys together when adding jobs.

- `server` builds, vets and tests; `race` tests accounts separately.
- `acceptance` and `upgrade` each build their own fixtures. Only `upgrade`
  needs full history for both archived revisions.
- `contract` alone installs Bun. `scripts` checks shell scripts and runs the
  isolated owners-sync harness without installing Go.

Hosted Go jobs use setup-go's module and build caches. Distinct dependency
file sets avoid competing to save different builds to one immutable key.
The three non-server modules have `go.mod` but no `go.sum` today; include
both paths and use `-count=1` to rerun tests even when external fixtures
change. Self-hosted server jobs reuse local Go caches.

**PR #82:** When integrating its changed-test guardrails, retain the base/head
history they need in the job that performs the comparison. Do not rely on
`upgrade`'s checkout in another job. Keep the guard mandatory, either as a
step of a required lane or as a direct dependency of `check` with the matching
key. Recheck PR and push comparison ranges and the failing-guard case.

## Evidence and follow-up

**Measured before this change:** acceptance alone took about 287 seconds in
the supplied eight hosted runs. No hosted after-times were measured here.

**Projection:** ordinary feature updates with an open PR go from two CI runs
to one. With enough slots, the serial server sum becomes the longest lane,
plus scheduling and aggregation. A single self-hosted runner still serializes
jobs. Extra checkouts, cold builds, cache transfers and queueing can increase
runner minutes. At the previous acceptance duration, parallelism alone cannot
reach two minutes.

For subsequent normal runs, compare matched before/after medians and p95s by
runner OS, cold/warm cache and event. Record event-to-last-required-check time
across workflows, queue wait, each job's checkout/setup, cache hit and transfer
time, build/vet/test, race, acceptance cases and teardown, upgrade, contract,
scripts, each module, aggregate delay, cancellation count and total runner
minutes. Identify the actual longest path before splitting further.

Offline checks: `actionlint .github/workflows/ci.yml` (1.7.12), YAML comparison
against the previous server commands and module matrix, event/filter inspection,
local expression simulations for runner selection and concurrency, and executing
the aggregate shell with synthetic `needs` results (51 cases). ShellCheck and
the 11 owners-sync stub cases also passed. These are not hosted workflow runs.
