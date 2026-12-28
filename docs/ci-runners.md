# CI runners

`CI` and `mm desktop smoke` pick their runner from repository
variables. An empty or missing variable falls back to the GitHub-hosted runner,
so nothing changes for a repository that sets none.

| Variable | Job | Hosted fallback |
|---|---|---|
| `CI_RUNNER_SERVER` | `CI` server lanes (`server`, `race`, `acceptance`, `upgrade`, `contract`, `scripts`); forks, module tests and the `check` aggregate always use GitHub-hosted runners | `ubuntu-24.04` |
| `MM_RUNNER_MACOS` | `mm desktop smoke / mm (macos)` | `macos-latest` |
| `MM_RUNNER_WINDOWS` | `mm desktop smoke / mm (windows-powershell)` and `mm (windows-pwsh)` | `windows-latest` |

Each value is the JSON form of `runs-on`: a string or a list of labels.

```sh
gh variable set MM_RUNNER_MACOS  -R GabrielMendonca1/megamind --body '["self-hosted","macOS","megamind"]'
gh variable set CI_RUNNER_SERVER -R GabrielMendonca1/megamind --body '["self-hosted","macOS","megamind"]'
gh variable delete MM_RUNNER_MACOS -R GabrielMendonca1/megamind   # back to hosted
```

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
user's files and credentials. Keep the repository private and do not run pull
requests from forks on these runners.
