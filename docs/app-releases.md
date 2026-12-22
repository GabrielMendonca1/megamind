# Megamind desktop app update feed

Control serves the update feed of the Megamind desktop app (megamind-app, a
Herdr fork) under the base URL

    https://megamind.ogtecnologia.com.br/app-releases

This is the value for the app's `HERDR_RELEASES_URL` (`src/update.rs`) and for
`RELEASES_URL` when the release workflow writes `manifest.json`. All routes are
public `GET`/`HEAD` without auth; there is no upload endpoint.

| Route | Source | Caching |
| --- | --- | --- |
| `/app-releases/app/latest.json` | `app/latest.json` | `no-cache` |
| `/app-releases/app/install.sh`, `install.ps1` | `app/install.sh`, `app/install.ps1` (copies of the current version's) | `no-cache` |
| `/app-releases/app/<version>/<file>` | `app/<version>/<file>` | `public, max-age=31536000, immutable` |
| `/app-releases/core/<suffix>` | not hosted | `302` to `https://releases.herdr.dev/core/<suffix>` (query kept) |

`latest.json` is served only if it is valid JSON (at most 64 KiB) with a
semver `version`; otherwise 404. `<version>` must be semver (same rule as
`/mm/<version>`), `<file>` a single name of `[A-Za-z0-9._-]` starting with a
letter or digit. Only regular files are served; directories, hidden files,
nested paths, encoded slashes and non-canonical paths return 404 (never a
redirect). Content types: `.json` `application/json`, `.md`
`text/markdown`, `.tar.gz` `application/gzip`, others
`application/octet-stream`. Versioned files ignore conditional headers (no
304), as with `/mm/`.

The host directory is `/opt/megamind-site/app-releases`, read by the
website (`website/`, `-app`), which checks and publishes it as static files. Keep
no unrelated files in it. Layout:

```
/opt/megamind-site/app-releases/
  app/latest.json                 # copy of the current manifest.json
  app/<version>/manifest.json
  app/<version>/changelog.md
  app/<version>/herdr-app-<os>-<arch>.tar.gz
```

The `targets.<os>-<arch>.url` entries in the manifest must point to
`https://megamind.ogtecnologia.com.br/app-releases/app/<version>/<file>`, and
`sha256` must match the published bytes. The updater checks the sha256; there is
no separate signature in this feed.

## Publish a release (authorized operator only)

Never overwrite a published version: versioned files are cached as immutable.
Publish the version directory first and replace `app/latest.json` last, with an
atomic `mv` on the same filesystem, so clients never see a pointer to missing
files. From the directory holding the release outputs (`dist/` from the app's
release build plus `CHANGELOG.md`), replace `SITE_HOST` with the site
deployment's SSH hostname:

```sh
version=0.1.21
base=/opt/megamind-site/app-releases/app
# /opt/megamind-site/app-releases/app must exist on SITE_HOST, be writable by
# the deploy user and readable by the website.
python3 -c 'import json,sys; d=json.load(open("dist/manifest.json")); assert d["version"]==sys.argv[1], d["version"]' "$version"
ssh SITE_HOST "set -eu; test ! -e $base/$version; mkdir $base/.$version.staging"
scp dist/herdr-app-*.tar.gz dist/manifest.json SITE_HOST:$base/.$version.staging/
scp CHANGELOG.md SITE_HOST:$base/.$version.staging/changelog.md
ssh SITE_HOST "set -eu; cd $base; test ! -e '$version'; cd '.$version.staging'; sha256sum herdr-app-*.tar.gz; cd ..; chmod 755 '.$version.staging'; chmod 644 '.$version.staging/'*; mv '.$version.staging' '$version'; cp '$version/manifest.json' .latest-new.json; chmod 644 .latest-new.json; mv -f .latest-new.json latest.json"
```

Then write the website again (`docs/one-server.md`, "The website").

Compare the printed sha256 values with `targets.*.sha256` in the manifest
before relying on the release. Smoke:

```sh
curl -fsSL https://megamind.ogtecnologia.com.br/app-releases/app/latest.json
curl -fsSI https://megamind.ogtecnologia.com.br/app-releases/app/$version/changelog.md
curl -sI https://megamind.ogtecnologia.com.br/app-releases/core/latest.json   # 302 to releases.herdr.dev
```

To stop a bad release from spreading, point `app/latest.json` back to an
earlier version's `manifest.json` with the same `cp` + `mv -f`. The updater only
installs versions newer than the running one, so clients already on the bad
version stay there until a higher version is published.

The core (`herdr-core`) is not published here; `core/*` follows upstream Herdr.
