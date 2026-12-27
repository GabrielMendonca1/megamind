# mm releases

mm is installed and updated from the GitHub releases of the project, signed. A
server can offer the same files to a team without access to GitHub.

## Who releases: `node/release/`

| File | What |
|---|---|
| `origin` | The releases address: `https://github.com/<owner>/<repository>/releases` |
| `key.pub.pem` | The public half of the RSA-3072 signing key |
| `apply.sh` | Writes both into the installers and their copies in `server/` and `website/` |

Nothing else names them. **A fork releases its own mm** like this:

```sh
node/release.sh --init-key > /tmp/key.pub.pem     # the private key goes to ~/.config/megamind/release/mm-release.key
mv /tmp/key.pub.pem node/release/key.pub.pem
echo https://github.com/acme/megamind/releases > node/release/origin
node/release/apply.sh                             # then commit
gh secret set MM_RELEASE_SIGNING_KEY < ~/.config/megamind/release/mm-release.key
```

Keep the private key out of the repository and keep a copy of it: an installed
mm accepts updates under the key it was built with and no other.

## Publish

```sh
git tag v1.2.3 && git push origin v1.2.3          # a commit of main
```

`.github/workflows/release.yml` builds the six binaries, signs, checks the
result with mm's own updater and publishes. Without the secret, or with a key
that is not `key.pub.pem`, it fails and publishes nothing. `v1.2.3-rc.1` becomes
a pre-release, which nobody gets by itself. Never replace the files of a
published version. To withdraw one, publish a newer version: mm never goes back.

A release has `mm-darwin-arm64`, `mm-darwin-amd64`, `mm-linux-arm64`,
`mm-linux-amd64`, `mm-windows-amd64.exe`, `mm-windows-arm64.exe`, `SHA256SUMS` (`version <v>`, `channel production`, then
`<sha256>  <name>`), `SHA256SUMS.sig` (RSA PKCS#1 v1.5 over SHA-256 of it),
`latest` (the version) and both installers. This is not OS code signing.

`node/release.sh 1.2.3` makes the same files by hand in `node/release-dist/`,
from a clean clone that is not a linked worktree.

## Install

`/install.sh` and `/install.ps1` of any Megamind server, or of a release:

```sh
curl -fsSL https://github.com/GabrielMendonca1/megamind/releases/latest/download/install.sh | sh
```

An installer that came from a server leaves that address in mm, so `mm login`
needs none. The project's own knows no server, and neither does mm: `mm login`
asks for the address.

**A server with its own files.** Put a release in `mm/` of the server's data (or
`MEGAMIND_MM_RELEASES`): a folder `<version>/` with its files, and `latest`
beside it. The installers served there then download from that server only.
Everything is signed, so the server needs no trust.

**Such an mm still updates from the release page, not from the server.** One
source means that no server can hold back a security update, and a server that
stops refreshing its folder does not freeze its team. A team without GitHub
updates by refreshing the folder and running the server's install command again.

The installers check the signature, the version, the channel and the SHA-256,
and keep the previous binary beside the new one. They follow at most three
https redirects from GitHub and none from a server. Autostart is a LaunchAgent
on macOS and a per-user scheduled task on Windows (or the `Run` key if that is
denied); `MM_NO_AUTOSTART=1` skips it. `MM_BASE_URL` and `MM_TEST_PUBLIC_KEY`
are for tests and work only with `http://127.0.0.1:<port>`.

**Linux.** `install.sh` needs `curl`, `openssl` and systemd. Run it as the person mm
works for, signed in as them (not with `su` from root): mm is a service of that
user, `~/.config/systemd/user/megamind-mm.service`, and its log is
`journalctl --user -u megamind-mm`. It must outlive the login, so the installer turns
on lingering, or prints the `sudo loginctl enable-linger` to run. On a server without a
browser, `mm login` prints the address to open, and over SSH also the tunnel that
brings the browser's answer back. Without a keyring the logins are in
`~/.config/megamind/mm/vault.json` (0600). Teams also need Linux 6.12 and Git 2.41
(`docs/design/teams.md`): Debian 13 has both.

## Self-update

- **What it reads.** `<origin>/latest/download/latest`, then `SHA256SUMS`,
  `SHA256SUMS.sig` and the binary in `<origin>/download/v<version>/`. No GitHub
  API. Every hop is https, with at most three redirects and a size limit.
- **What it accepts.** The compiled-in key, its own channel, the version that
  `latest` named, a strictly newer version and the signed SHA-256.
- **When.** About 2 minutes after the daemon starts, then every hour, with
  ±10 minutes. `MEGAMIND_AUTO_UPDATE=0` turns that off. `mm update` installs now
  and `mm update --check` only reports.
- **Minimum version.** With `MEGAMIND_MM_MIN_VERSION` on the server, its answers
  carry `Megamind-Min-Mm`, and an older mm checks at once (at most every 10
  minutes). Publish first, then raise the minimum.
- **Install.** The file is downloaded beside the binary, checked, started once
  as `mm version` and swapped in. Only the binary where the installers put it
  updates itself (`~/.local/bin/mm`, `%LOCALAPPDATA%\Programs\Megamind\mm.exe`).
- **Restart.** Only when no delivery is unacknowledged, no reply is being sent,
  no command or local write is running and no sign-in is waiting. Agents run in
  their own processes and go on.
- **Rollback.** The new version has one minute to answer on its local API as
  itself. If it fails, or starts three times without getting there, the previous
  binary comes back and that version is not tried again.

## The bridge for mm 0.5.0

mm 0.5.0 knows one site, `https://megamind.ogtecnologia.com.br` (S), and
companies at addresses of their own. On the day of the move each of those
addresses becomes a server of its own, with a copy of S's accounts and sign-ins
taken at the same moment, and S stops signing people in. The bridge has two
halves.

**What S keeps serving.** 0.5.0 updates itself only from S and refuses redirects.
It needs **one** more update from there; after that it uses GitHub. So S answers
503 to everything (`/token`, discovery, `/api/…`), and these files directly:

- `/mm/latest`
- `/mm/<v>/SHA256SUMS` and `/mm/<v>/SHA256SUMS.sig`
- `/mm/<v>/mm-darwin-arm64`, `mm-darwin-amd64`, `mm-windows-amd64.exe`,
  `mm-windows-arm64.exe`

503 matters: 0.5.0 takes it as "try later" and goes on with the companies by its
device credentials, also after a restart. A 400 or 401 on `/token` or discovery
would sign it out.

`<v>` is the first release made by `release.yml`, byte for byte as on GitHub.
It does not have to follow later releases. It must be signed with the key 0.5.0
carries, so do not change `key.pub.pem` before the bridge ends.

**What the new mm does with 0.5.0's state** (`node/internal/engine/from050.go`).
The addresses of the account's companies become its servers. Each takes the one
refresh token 0.5.0 left, once, and gives its own. The computers, their
credentials, folders and session files stay. mm keeps the old token until every
server took it or refused it; one that is away is asked again at the next sync; one
that refuses needs `mm login <address>`, for its companies only. Personal sessions, which
went to S, stay on the computer until the person chooses a server for them (`mm home
<address>`). An account whose
companies were all at S's own address keeps S as its one server.

What the servers must have at the start, or the person signs in again: the
accounts, sign-in families and refresh tokens of S, taken when S stopped renewing;
the hub's own devices; and `MEGAMIND_URL` equal to the hub's old origin.

**Order:** the move; publish `<v>` on GitHub; put its files at S and point `latest`
at it; then publish the website, whose setup scripts read the version from GitHub.

**Until when:** 30 days in a row with no request for `/mm/latest` at S. An installed
mm of 0.5.0 asks every hour and a newer one never does, so any request there is
somebody who still needs it: `Go-http-client` is mm 0.5.0, anything else an old
Desktop or a setup script saved earlier. Turn on Caddy's access log (`log` in the
site block) for that time and count:

```sh
jq -r 'select(.request.uri == "/mm/latest") | [.ts, .request.headers["User-Agent"][0]] | @tsv' access.log
```

Then delete both halves: S; `from050.go` and its test, `Server.From050`
and the calls to them; and `e2e/directory/upgrade.*`. A computer
that was off all that time gets the new mm by running the installer once, and signs
in again.
