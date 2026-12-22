# mm desktop releases (§14.1)

Every server offers `/install.sh`, `/install.ps1`, `/mm/latest` and
`/mm/<version>/<file>` at its own address, signed out. Versioned files have
immutable caching, the installers and the latest pointer `no-cache`. The files
come from a folder: `mm/` in the server's data, or `MEGAMIND_MM_RELEASES`.
Keep no unrelated files in it.

**A team's own server.** Copy the folder of a release and a `latest` file with
its version into that folder. The installers served there then name that
server only: they download from it, and the installed mm signs in to it.
Nothing needs to be trusted on the way, because the installers check our
signature. Without releases there, the installers are the official ones and
download from our address.

**Ours** is `https://megamind.ogtecnologia.com.br`, with the folder
`/opt/megamind-site/releases`. Use a new version for every release, never overwrite
an already-published version.

## Provision once (release owner)

The private signing key stays outside the repo and is not deployed to any server.
These commands create it with mode 0600 and install **only** its public pin:

```sh
node/release.sh --init-key > /tmp/mm-release-owner.pub.pem
node/install/embed-key.sh /tmp/mm-release-owner.pub.pem
```

`embed-key.sh` prints the SHA-256 fingerprint of the DER public key and updates
`node/install/mm-release.pub.pem`, both installers, and their checked-in
copies in `server/` and `website/`. Verify and commit those public files. Until provisioned,
production signing and installer verification fail closed. Key changes require
redeploying the server so it serves the newly pinned installers.

## Publish a release (authorized operator only)

With the pin provisioned and the matching server deployed, run from the
root of a clean standalone Git clone (not a linked worktree). Before signing,
`release.sh` checks that Go stamped each binary with this checkout's exact
`HEAD` and `vcs.modified=false`. Keep outputs ignored or outside the clone.
Replace `SITE_HOST` with the site deployment's SSH hostname:

```sh
version=1.2.3
node/release.sh "$version"
# First ensure /opt/megamind-site/releases exists on SITE_HOST, is writable
# by the deploy user and readable by the server (UID 10001).
ssh SITE_HOST "test ! -e /opt/megamind-site/releases/$version && mkdir /opt/megamind-site/releases/.$version.staging"
scp node/release-dist/"$version"/* SITE_HOST:/opt/megamind-site/releases/.$version.staging/
ssh SITE_HOST "set -eu; cd /opt/megamind-site/releases; test ! -e '$version'; chmod 755 '.$version.staging'; chmod 644 '.$version.staging/'*; mv '.$version.staging' '$version'; printf '%s\n' '$version' > .latest-new; chmod 644 .latest-new; mv -f .latest-new latest"
```

`SHA256SUMS` starts with `version <v>` and `channel production|testing`, followed by `<sha256 hex><two spaces><name>` entries. The installers verify the signature, the requested version, the channel, and the staged file before promotion. `MM_TAGS=testing` requires an explicit non-production `MM_SIGNING_KEY`, and `SHA256SUMS.sig`
is a raw binary RSA-3072 PKCS#1 v1.5 signature over SHA-256 of those exact
bytes. The four signed binaries are for macOS and Windows (amd64/arm64).
`node/build.sh` retains the Linux build for CI/development. These are signed
release manifests, not OS code-signing certificates; installations under
organization policies that require a signed executable need separate review.
To roll back a release, atomically repoint `latest` to an existing signed
version. The installers also leave a previous binary beside the current one.

## Self-update (mm 0.5.0 and later)

The installed mm keeps itself current; nobody runs the installer again.

- **What it reads.** The same files as the installers: `/mm/latest`, then
  `/mm/<v>/SHA256SUMS` and `SHA256SUMS.sig`. mm verifies the signature with the
  release public key compiled into it (`node/internal/update/mm-release.pub.pem`,
  kept identical to `node/install/mm-release.pub.pem` by `embed-key.sh` and a
  test), requires `channel production`, the signed `version` equal to
  `latest`, a strictly newer version (never a downgrade) and an entry for its
  platform. The binary must match the signed SHA-256. Production builds only
  talk to `https://megamind.ogtecnologia.com.br`; redirects are refused.
  Updating from the server one is signed in to is the next step
  (`docs/one-server.md`).
- **When.** The daemon checks 2 minutes after it starts, then every hour
  (±10 minutes). `MEGAMIND_AUTO_UPDATE=0` turns that off; `mm update` installs
  now and `mm update --check` only reports.
- **Minimum version.** mm sends `Megamind-Mm-Version` to the server.
  When the server has `MEGAMIND_MM_MIN_VERSION` set, every answer carries `Megamind-Min-Mm`; an mm below it checks at once (at most every
  10 minutes) instead of waiting for the hour. Publish the release first, then
  raise the minimum. Requests without `Megamind-Mm-Version` come from an mm
  older than 0.5.0.
- **Install.** The release is downloaded next to the binary as
  `.mm-update-*`, verified, run once as `<file> version`, then swapped in: on
  macOS one rename (the old binary stays as `mm.previous`); on Windows the
  running `mm.exe` is renamed to `mm.previous.exe` and the new file takes its
  name (an older previous still in use becomes `.mm-old-*`, removed on a later
  start). Only the binary at the installers' path updates itself
  (`~/.local/bin/mm`, `%LOCALAPPDATA%\Programs\Megamind\mm.exe`); a copy
  inside an app bundle or a build tree is left alone.
- **Restart.** The daemon restarts into the new version only when no delivery
  is handed out and unacknowledged, no outbox item is being sent, no hub
  command is running, no local write request is running and no sign-in is
  waiting. Held outbox items and local inboxes are on disk; headless Agents
  run in their own `mm agent-host` processes and keep running. On macOS the
  daemon `exec`s the new binary (same PID, so launchd sees no exit); on Windows
  it starts the new one detached and watches it until it commits.
- **Probation and rollback.** `state/update.json` records the update. The new
  version commits after one minute when its local API answers with its own
  version and PID. If the health check fails, or the new version starts three
  times without committing (launchd restarts a crashing daemon), the previous
  binary comes back and that version is never installed again on this machine
  (a newer one is).

### First self-updating release (owner)

1. Merge the self-update branch; deploy nothing yet.
2. In a clean standalone clone of `main`: `node/release.sh 0.5.0` (the local
   key, as today) — or run the `mm desktop smoke` workflow by hand with
   `version = 0.5.0` after adding the repository secret
   `MM_RELEASE_SIGNING_KEY` (the PEM of the same key) and download the
   `mm-0.5.0` artifact. Either way: four binaries, `SHA256SUMS`,
   `SHA256SUMS.sig`.
3. Publish it exactly as in "Publish a release" above (staging directory,
   rename, then repoint `latest`).
4. Machines with mm 0.5.0+ need nothing from then on. Older mm has no updater:
   it gets 0.5.0 once through the Desktop (the old Electron app updates the
   installed mm from `/mm/latest` by itself; the new Desktop does it with the
   patch in the self-update PR), or by running the installer once.
5. Once most machines report `Megamind-Mm-Version`, set `MEGAMIND_MM_MIN_VERSION`
   to the oldest version you still accept.

## Install and smoke

```sh
f=$(mktemp) && c=$(curl -qfsS --proto '=https' --tlsv1.2 -o "$f" -w '%{http_code}' https://megamind.ogtecnologia.com.br/install.sh) && [ "$c" = 200 ] && sh "$f"; s=$?; rm -f "$f"; (exit $s)
```

```powershell
& { $r = Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -ErrorAction Stop https://megamind.ogtecnologia.com.br/install.ps1; if ([int]$r.StatusCode -ne 200) { throw 'MM bootstrap requires HTTP 200' }; iex $r.Content }
```

The official bootstrap URLs are direct responses, not redirects. The curl
bootstrap ignores curlrc, permits only HTTPS, and does not follow redirects.
The Windows bootstrap disables redirects and evaluates only HTTP 200 bodies. In Windows PowerShell 5.1, `irm -MaximumRedirection 0` alone can still return and execute a redirect body when piped into `iex`. CI probes both PowerShell
5.1 and 7 with a 302 whose response body and target are executable test text,
and requires rejection without executing either. Both installers also disable
redirects for their own downloads and require HTTP 200.

No admin is required under standard policy. macOS uses a LaunchAgent. Windows
registers a limited interactive per-user scheduled task, falling back to
`HKCU\Software\Microsoft\Windows\CurrentVersion\Run` if denied. It invokes a
local `wscript.exe` launcher, which starts `mm daemon` without a visible console
and returns the exit status to Task Scheduler. Neither registry startup nor the
launch agent/task is written with `MM_NO_AUTOSTART=1`.

The native CI smoke uses a temporary home and signed `testing` builds. Both
installers accept test public keys **only** with an explicit HTTP
`127.0.0.1:<port>` base and refuse download redirects. The Windows override is
a hex RSA modulus with exponent 65537; the macOS override is a PEM public key.
Production URLs always use the embedded pin. The daemon's testing build trusts
only the supplied extra test certificate for the loopback fake site; the
smoke completes the fake site's login without a real account, checks a matched
Git clone via `mm onboard --dry-run`, and initializes stdio MCP.

CI runs Windows PowerShell 5.1 and PowerShell 7, with Scheduled Task autostart enabled in the PowerShell 7 variant. The macOS CI variant enables LaunchAgent autostart; if GUI bootstrap is unavailable, it validates the plist and starts the daemon directly. `mm onboard --dry-run` requires the running daemon and does not persist a plan or act on catalog denials.
