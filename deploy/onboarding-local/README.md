# Local onboarding stage

This is **not** a public deployment. The only exposed ports are bound to 127.0.0.1 on the Docker host. Use a local Docker context. Go, Docker Compose, Python 3.10+, OpenSSL, curl and an internet connection for fetching public artifacts are required. No hosted secrets, GitHub credentials, production mail, production SQLite, global certificate trust or DNS changes are needed.

```sh
./deploy/onboarding-local/stage.sh up
./deploy/onboarding-local/stage.sh ps
python3 deploy/onboarding-local/check.py
# Optional real downloads, normal user on macOS arm64 only:
./deploy/onboarding-local/verify-macos.sh
# When finished:
./deploy/onboarding-local/stage.sh down
```

`http://localhost:18088/` is a **read-only preview** of the landing page, downloads listing, docs and health. Downloads and sign-in require the TLS stage. `https://localhost:18443/` uses the lab's private CA. For tests use `curl --cacert "$HOME/.local/state/megamind-onboarding-stage/ca.crt" https://localhost:18443/health`. Do not disable TLS checks or trust a development CA globally. Control and mail have only an internal Docker network. The proxy reaches control on that network. Control has its own disposable database and keys in `$STAGE_DIR` (default `$HOME/.local/state/megamind-onboarding-stage`); `down` preserves them. Do not commit this directory. `stage.sh` builds from the current `control` tree or an explicitly selected absolute `STAGE_CONTROL_SOURCE` directory. To refresh the pinned desktop snapshot, use `python3 deploy/onboarding-local/releases.py "$HOME/.local/state/megamind-onboarding-stage/releases"` while the stage is down.

## What is tested

- `check.py` exercises HTTPS, both desktop installer digests, six downloads, signature verification and delivery status. A synthetic mail service supports only `delivered`, `bounced`, `failed`, `suppressed`, `delivery_delayed` at `example.test`. It sends a signed event *before* acknowledging the request. It discards messages and never forwards or logs codes. No sign-in is possible through this service. Tests consume normal login budgets: avoid running more than three rounds per hour against the same state. End-to-end login and browser consent use the separate Go test fixture (`TestBrowserJourney`), never a real mailbox.
- `verify-macos.sh` uses a fresh disposable home and a macOS sandbox. It runs the **install phase** of the actual downloaded assistant, including real signed packages, verifies desktop code signing and `agent`, `mm` and `hc` versions, and repeats to check for redundant downloads. The browser login step, daemon autostart, Launch Services registration and GUI are intentionally excluded. The test refuses a system-wide Megamind app. It deletes its scratch directory on exit.
- Native orchestration tests use **offline stand-ins** for network downloads, packages and `mm`. In `control/`, run `MM_SETUP_SHELL=bash go test -count=1 -v -run '^TestSetupAssistant$' .` on Apple Silicon. In Windows PowerShell set `$env:MM_SETUP_SHELL='powershell'` (or `'pwsh'`), then `go test -count=1 -v -run '^TestSetupAssistant$' .`. On macOS `pwsh` is a portability check, not Windows validation. A test-only copy skips the elevated-runner check in the fixture; no installer receives a test-mode switch. A real Windows x64 machine under a non-admin account is still required before release.

## Next stage

Real provider validation requires a dedicated non-production HTTPS hostname, verified sender, restricted API key and Resend webhook registration with a separate signing secret. Follow `control/README.md` in a separate deployment. Never expose this simulator or its credentials as a public webhook. Test against approved destinations. Report acceptance by Resend, delivery to a server, login and actual collaboration separately.
