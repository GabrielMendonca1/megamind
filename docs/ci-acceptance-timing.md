# Directory acceptance timing

The recurring 30 seconds are the **reply review window**, not an idle sleep in the test. In `node/internal/engine/outbox.go`, `maybeHoldOutbox` schedules a final cross-person reply for `defaultOutboxHold` (30 s). `autoSendOutbox` eventually calls `SendOutbox`. Faster inbox polling cannot release a draft.

The old harness waited for seven such replies in sequence. In a local baseline through `talk`, timing `Team.answer` with `time.monotonic()` gave **30.06 s and 30.04 s**. Immediately after each `reply_request`, the answering person's account-scoped `GET /v1/outbox` showed auto enabled, `hold_seconds=30` and one matching scheduled `done` draft. The 60 s waits are delivery deadlines, not the cause.

## Harness change

- `talk` reads both questions before submitting both replies, then waits concurrently for both real automatic deliveries. Each session gets one reader and its own 60 s deadline, without a head start for the second reply. Either reader's assertion failure fails the case.
- For the two agent questions and the three questions spanning server restarts, use the desktop's **Send now** action (`POST /v1/outbox/{id}/send`, `node/internal/api/outbox.go`). This calls the same `SendOutbox` as the timer, without editing the result. Like `guarantees.py` G3b, this avoids repeating the review wait. Unlike a blanket flush, it requires exactly one draft for the company and request in the answering account, with the intended result, status and auto-send scheduled. A missing or ambiguous match fails the test.
- The recipients still have to observe the answers via session deliveries or agent inboxes. No production settings, timeouts, permissions, restart checks, negative observation windows or network guards change.

## Measurements and estimate

| Case | Prior hosted, supplied (8 runs) | After, local (1 run) |
| --- | ---: | ---: |
| `talk` | 60 s | 30.15 s |
| `agents_speak` | 60 s | 0.20 s |
| `restart` | 32 s | 1.48 s |
| `one_stops` | 63 s | 3.33 s |
| Full acceptance | 287 s | 104.81 s |

The local run used macOS arm64, a warm Go cache and isolated temporary homes. It measured overlapping auto-send timers before the two delivery readers were also made concurrent. Focused fixture tests checked concurrent deadlines, failure propagation, draft selection and the inherited `Board.answer` path for older mm. These are **not** paired hosted measurements. The projected saving is six serial 30 s holds, or about 180 s. With otherwise unchanged timings that would put hosted acceptance near 107 s, not a prediction for the whole CI workflow. Check future hosted case times and build overhead separately before drawing conclusions.

## First hosted result

[GitHub Actions](https://github.com/GabrielMendonca1/megamind/actions/runs/52397517852)
passed the acceptance step in 129 s, with 30.11 s for `talk`, 0.14 s for
`agents_speak`, 1.53 s for `restart` and 3.12 s for `one_stops`. The job
including setup and teardown took 149 s. This is one run, not a median.

## Reproduce

From the repository root with Go 1.26.3 and dependencies already cached, run the same entry point as `bash e2e/directory/acceptance.sh` with offline builds and limited Go parallelism:

```sh
(
  cd e2e/directory
  time env GOTOOLCHAIN=go1.26.3 python3 -B - <<'PY'
import acceptance as a
a.base.ENV.update(GOPROXY='off', GOFLAGS='-p=2', GOTELEMETRY='off')
raise SystemExit(a.main())
PY
)
```

Use `acceptance.<case>` lines for monotonic wall times (also printed on failure). Each reply logs its action and configured hold, not content or credentials. The command total includes builds and cleanup; case times do not. Compare like runner OS and cache state, and check that both auto-sends, five explicit sends and the final no-outside-request assertion pass.
