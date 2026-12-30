# CI runners

`CI` and `mm desktop smoke` pick their runner from repository
variables. An empty or missing variable falls back to the GitHub-hosted runner,
so nothing changes for a repository that sets none.

| Variable | Job | Hosted fallback |
|---|---|---|
| `CI_RUNNER_SERVER` | `CI` server lanes (`server`, `race`, `acceptance`, `upgrade`, `contract`, `scripts`); forks, module tests and the `check` aggregate always use GitHub-hosted runners | `ubuntu-24.04` |
| `MM_RUNNER_MACOS` | `mm desktop smoke / mm (macos)`, `CI / go (node)`, `CI / tests-of-the-change (macos-latest)` and `Release mm`; forks always use GitHub-hosted runners | `macos-latest` |
| `MM_RUNNER_WINDOWS` | `mm desktop smoke / mm (windows-powershell)` and `mm (windows-pwsh)` | `windows-latest` |

Each value is the JSON form of `runs-on`: a string or a list of labels.

```sh
gh variable set MM_RUNNER_MACOS  -R GabrielMendonca1/megamind --body '["self-hosted","macOS","megamind"]'
gh variable set CI_RUNNER_SERVER -R GabrielMendonca1/megamind --body '["self-hosted","macOS","megamind"]'
gh variable delete MM_RUNNER_MACOS -R GabrielMendonca1/megamind   # back to hosted
```

## Mac coverage across workflows

`CI / go (node)` uses hosted `macos-latest` (arm64), or `MM_RUNNER_MACOS`. It runs vet and
`go test -count=1` with `MM_TEST_RELEASE_SCRIPT=1`: the updater verifies a
six-target release built with a temporary test key. It remains part of
`modules` under the required `check`. No path filter or desktop job result
controls this test. The release script distinguishes its Go cache key from
that of the desktop smoke, so a smoke-only build cannot claim the same key.

| Event | CI node + release test | Default hosted `mm (macos)` |
|---|---|---|
| Main push or same-repo PR matching desktop paths | Yes | Guards + installer smoke |
| Any tag push (path filters ignored) | Yes | Guards + installer smoke |
| Main push or same-repo PR outside desktop paths | Yes | Workflow filtered out |
| Fork PR or missing head repository | Yes, subject to GitHub approval | Job skipped or workflow filtered out |
| Desktop manual dispatch, any ref | No | Guards + native and release tests + installer smoke |
| Other branch push | No | No (PR events run separately) |

Both workflows use the same default PR activities (open, synchronize, reopen).
Every automatic desktop trigger is also a CI trigger. Keep them aligned:
rerunning desktop alone does **not** rerun the required node check. For any
active desktop row, setting `MM_RUNNER_MACOS` retains native and release tests
on that pool too. Hosted smoke includes autostart.
Linux and Windows coverage is unchanged.

Offline verification: `actionlint` 1.7.12 on both workflows, 360 simulated
combinations of events, paths, trust and runner variables using the workflow
conditions, and 35 synthetic `needs` inputs to the aggregate shell. These
checks do not measure hosted performance.

## Mac capacity without extra spend

This removes one hosted native suite per overlapping run, **not** a Mac job.
Both jobs still need arm64 capacity and the required lane now builds a test
release even on CI-only paths. Net latency savings are unmeasured. Compare
queue time separately from execution across repositories sharing the account.
Stagger discretionary dispatches and avoid redundant reruns during contention;
let newer revisions supersede stale runs of the same PR. If GitHub reports a
capacity incident, retry only affected jobs after recovery within the existing
budget, or lend a Mac of your own (below). Do not substitute Intel runners.

## What a self-hosted runner needs

- `CI` server lanes: bash, git, jq, ssh-keygen, shellcheck, Python 3, OpenSSL
  and a C toolchain. Go and Bun are installed where needed. Each lane can run
  on macOS or Linux. A single runner processes jobs serially; see [CI speed](ci-speed.md).
- `mm desktop smoke`: git, bash (Git Bash on Windows), openssl and PowerShell 7
  (`pwsh`); the `windows-powershell` job also uses Windows PowerShell 5.1.

Use a label that only this repository's runner has (`megamind`), so the jobs
never land on a runner registered for another repository on the same machine.

## Autostart is hosted-only

With `MM_SMOKE_AUTOSTART=1` the smoke registers the real LaunchAgent
(`br.com.ogtecnologia.megamind.mm`) or the `Megamind mm` scheduled task of the
logged-in user. On a self-hosted runner that would replace that person's own mm
daemon, so the workflow sets it to `0` whenever the runner variable is set. The
rest of the smoke uses temporary homes and fixture keys and leaves
`~/.config/megamind` alone.

The autostart path therefore has evidence only from hosted runs.

## Registering a runner

```sh
mkdir -p ~/actions-runners/megamind && cd ~/actions-runners/megamind
# download and unpack the runner release for the machine, then:
./config.sh --unattended --url https://github.com/GabrielMendonca1/megamind \
  --token "$(gh api -X POST repos/GabrielMendonca1/megamind/actions/runners/registration-token --jq .token)" \
  --name <machine>-megamind --labels megamind --work _work
./svc.sh install && ./svc.sh start      # macOS: a per-user LaunchAgent
```

A job on a self-hosted runner runs as the user who installed it, with that
user's files and credentials, and this repository is public: a fork can write any
`runs-on` in its own workflow. So every outside contributor needs an approval
before a workflow runs (Settings → Actions → General), and never approve one that
changes a workflow while a runner is registered.

Lend a Mac only while it is needed: `--ephemeral` instead of the service takes one
job and unregisters. Set `MM_RUNNER_MACOS` first and delete it after, or the jobs
wait for a runner that is not there.
