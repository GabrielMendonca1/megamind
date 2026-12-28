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

Hosted observations (seconds, one run each):

| Run | Server job | Race job | Acceptance step | Acceptance job |
| --- | ---: | ---: | ---: | ---: |
| [First, before sharding](https://github.com/GabrielMendonca1/megamind/actions/runs/52397517852) | 281 | 404 | 129 | 149 |
| [Second, warm + sharded](https://github.com/GabrielMendonca1/megamind/actions/runs/52398667615) | 124 | 134 | 101 | 120 |

Acceptance previously took about 287 s across eight runs. Cache state and
sharding changed together; the table cannot isolate either effect or predict
full CI time. On run **52398667615**, hosted macOS arm64 capacity blocked
`go (node)`; it was cancelled with zero steps, not a failed test or a zero-second
pass. There was no successful end-to-end timing for that run.

`server/scripts/ci-test-shards.py` uses Go's `-exec` interface to run the same
compiled account and megamind test binaries in up to four processes. Each
process owns disjoint top-level tests and their subtests. This preserves the
race detector and avoids concurrent changes to process-wide test fixtures.
It falls back to the original command for other packages and unrecognized
lists. Compare with `-count=1` both ways to avoid cached results.

On one local macOS arm64 run of each configuration (Go 1.26.3, warm build
cache), `internal/megamind` passed in 182 s serial and 62 s sharded;
`internal/account -race` passed in 217 s serial and 84 s sharded. The same
379 and 112 top-level tests ran once each. A deliberately failing fixture
failed the command. Hosted timings may differ with CPU and cache availability.

## Repeatable measurements

Use saved GitHub REST JSON: one workflow run object and its complete jobs
response (`{"total_count": ..., "jobs": [...]}`) per `--sample`. Combine pages
first. Use first attempts only: reruns reuse the original creation time. The
[reporter](../scripts/ci_timings.py) reads local files only (Python 3 standard
library). From the repository root:

```sh
python3 -B scripts/ci_timings.py --evidence evidence.json \
  --sample serial serial-run.json serial-jobs.json \
  --sample sharded sharded-run.json sharded-jobs.json
python3 -B -m unittest discover -s scripts
```

Jobs JSON does not prove cache hits. Optionally supply evidence by **job ID**,
e.g. `{"123":{"cache":"warm","runner":"ubuntu-24.04/x64"}}`. Use `warm`
for confirmed restores, `cold` for confirmed empty caches, `mixed` for partial
hits, `none` for jobs without caching, otherwise `unknown`. Check saved setup
logs; never infer hits from duration. Use `runner` to supplement labels and
runner group with the actual image/architecture when comparing aliases or pools.

The report compares successful samples side by side for the same repository,
workflow, SHA, event, job, runner labels/group and cache class. Missing labels,
unknown/mixed caches or a single variant give descriptive statistics only.
Wait is run creation to job start (**scheduler plus dependencies**, not pure
queue time); execution is start to completion, including setup and teardown.
Elapsed is their sum per job. Each shows median, nearest-rank p90 and worst
seconds. Inspect excluded jobs separately, including pending jobs, failures
and cancellations. Zero steps alone does not establish why a job was cancelled.

### Benchmark protocol

- Pair serial and sharded observations on the same tested checkout, event,
  runner image/architecture, CPU allocation and Go version. Keep every flag
  (including race, tags, parallelism and `-count=1`) except the shard `-exec`.
  Alternate order, verify identical test coverage and repeat separately with
  equivalent warm caches and isolated empty caches. Seek at least ten pairs per
  class before interpreting p90. Unpaired workflow revisions are observations,
  not measured shard savings.
- For normal runs, inspect step times for checkout, cache transfers, builds,
  tests and teardown. Measure full green latency from the common event to the
  last required check across workflows, not by adding parallel job medians.
- Across repositories sharing Mac capacity, align saved snapshots by UTC window
  and resolved hosted arm64 label. Compare independent jobs' wait distributions,
  queued ages and zero-step cancellations alongside overlapping Mac jobs. Keep
  dependency-blocked jobs and other runner pools separate; check capacity
  notices and PR supersession before attributing delays.

## Prior offline checks

`actionlint .github/workflows/ci.yml` (1.7.12), YAML comparison
against the previous server commands and module matrix, event/filter inspection,
local expression simulations for runner selection and concurrency, and executing
the aggregate shell with synthetic `needs` results (51 cases). ShellCheck and
the 11 owners-sync stub cases also passed. These are not hosted workflow runs.
