# mm desktop releases (§14.1)

The public URLs are `https://megamind.ogtecnologia.com.br/install.sh`,
`/install.ps1`, `/mm/latest`, and `/mm/<version>/<file>`. Control serves
versioned files with immutable caching and the installers and latest pointer
with `no-cache`. The volume is `/opt/megamind-site/releases:/releases:ro`
(`MM_RELEASES_DIR` overrides `/releases` inside control). Keep no unrelated
files in that directory. Use a new version for every release, never overwrite
an already-published version.

## Provision once (release owner)

The private signing key stays outside the repo and is not deployed to control.
These commands create it with mode 0600 and install **only** its public pin:

```sh
node/release.sh --init-key > /tmp/mm-release-owner.pub.pem
node/install/embed-key.sh /tmp/mm-release-owner.pub.pem
```

`embed-key.sh` prints the SHA-256 fingerprint of the DER public key and updates
`node/install/mm-release.pub.pem`, both installers, and their checked-in
control embed copies. Verify and commit those public files. Until provisioned,
production signing and installer verification fail closed. Key changes require
redeploying control so it serves the newly pinned installers.

## Publish a release (authorized operator only)

With the pin provisioned and the matching control image deployed, run from the
root of a clean standalone Git clone (not a linked worktree). Before signing,
`release.sh` checks that Go stamped each binary with this checkout's exact
`HEAD` and `vcs.modified=false`. Keep outputs ignored or outside the clone.
Replace `SITE_HOST` with the site deployment's SSH hostname:

```sh
version=1.2.3
node/release.sh "$version"
# First ensure /opt/megamind-site/releases exists on SITE_HOST, is writable
# by the deploy user and readable by control (UID 10001).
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
