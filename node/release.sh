#!/bin/sh
set -eu
cd "$(dirname "$0")"
export GOTOOLCHAIN=${GOTOOLCHAIN:-go1.26.3} CGO_ENABLED=0
tags=${MM_TAGS:-}
case "$tags" in
  '') key=${MM_SIGNING_KEY:-$HOME/.config/megamind/release/mm-release.key}; channel=production;;
  testing) key=${MM_SIGNING_KEY:?testing requires an explicit fixture MM_SIGNING_KEY}; channel=testing;;
  *) echo 'unsupported build tag' >&2; exit 2;;
esac
case ${1:-} in
  --init-key)
    [ "$#" -eq 1 ] || exit 2
    umask 077
    mkdir -p "$(dirname "$key")"
    [ ! -e "$key" ] && [ ! -L "$key" ] || { echo 'Signing key already exists; refusing to overwrite.' >&2; exit 1; }
    tmp=$(mktemp "$(dirname "$key")/.mm-key.XXXXXX")
    trap 'rm -f "$tmp"' EXIT
    openssl genrsa -out "$tmp" 3072
    chmod 600 "$tmp"
    ln "$tmp" "$key"
    openssl rsa -in "$key" -pubout
    exit;;
esac
[ "$#" -eq 1 ] || { echo 'usage: release.sh <version> | --init-key' >&2; exit 2; }
version=$1
case $version in *[!A-Za-z0-9.-]*) exit 2;; esac
printf '%s\n' "$version" | grep -Eq '^v?[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}(-[A-Za-z0-9][A-Za-z0-9.-]{0,31})?$' || exit 2
[ -f "$key" ] || { echo 'Signing key is missing; use release.sh --init-key.' >&2; exit 1; }
# Go 1.26 looks for a .git directory. In a linked worktree (.git file)
# under another repository it can stamp the enclosing repository instead.
if [ "$channel" = production ]; then
    [ -d ../.git ] || { echo 'Production requires a standalone Git clone, not a linked worktree.' >&2; exit 1; }
    revision=$(git rev-parse --verify HEAD)
    changes=$(git status --porcelain --untracked-files=normal)
    [ -z "$changes" ] || { echo 'Production requires a clean checkout.' >&2; exit 1; }
fi
if [ "$channel" = production ] && [ "$(uname)" != Darwin ]; then
    echo 'Production requires macOS: mm for Mac carries a helper only it can build.' >&2; exit 1
fi
./presence.sh
base=${MM_RELEASES_OUT:-release-dist}
mkdir -p "$base"
[ ! -e "$base/$version" ] || { echo 'Release already exists.' >&2; exit 1; }
stage=$(mktemp -d "$base/.stage.XXXXXX")
abs=$(cd "$stage" && pwd)
trap 'rm -rf "$abs"' EXIT
openssl rsa -in "$key" -pubout > "$stage/signing.pub"
openssl pkey -pubin -in "$stage/signing.pub" -outform DER > "$stage/signing.der"
openssl pkey -pubin -in release/key.pub.pem -outform DER > "$stage/pinned.der"
if cmp -s "$stage/signing.der" "$stage/pinned.der"; then
    [ "$channel" = production ] || { echo 'Refusing the production key for a testing build.' >&2; exit 1; }
else
    [ "$channel" = testing ] || { echo 'Signing key does not match release/key.pub.pem.' >&2; exit 1; }
fi
rm "$stage/signing.pub" "$stage/signing.der" "$stage/pinned.der"
for target in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64 windows/amd64 windows/arm64; do
    os=${target%/*}; arch=${target#*/}; name=mm-$os-$arch
    [ "$os" != windows ] || name="$name.exe"
    GOOS=$os GOARCH=$arch go build -trimpath -tags "$tags" -ldflags "-s -w -X megamind/node/internal/engine.Version=$version -X megamind/node/internal/engine.ReleaseChannel=$channel" -o "$stage/$name" ./cmd/mm
    if [ "$channel" = production ]; then
        metadata=$(go version -m "$stage/$name")
        printf '%s\n' "$metadata" | awk -v rev="$revision" '
            $1 == "build" && $2 == "vcs.revision=" rev { matched = 1 }
            $1 == "build" && $2 == "vcs.modified=false" { clean = 1 }
            END { exit !(matched && clean) }
        ' || { echo "Incorrect or dirty build revision for $name; refusing to sign." >&2; exit 1; }
    fi
done
(
    cd "$stage"
    printf 'version %s\nchannel %s\n' "$version" "$channel"
    for name in mm-darwin-arm64 mm-darwin-amd64 mm-linux-arm64 mm-linux-amd64 mm-windows-amd64.exe mm-windows-arm64.exe; do
        result=$(openssl dgst -sha256 -r "$name") || exit 1
        digest=${result%% *}
        [ "${#digest}" -eq 64 ] || exit 1
        case "$digest" in *[!0-9a-f]*) exit 1;; esac
        printf '%s  %s\n' "$digest" "$name"
    done
) > "$stage/SHA256SUMS"
openssl dgst -sha256 -sign "$key" -out "$stage/SHA256SUMS.sig" "$stage/SHA256SUMS"
# What a GitHub release also carries: the pointer mm reads, and the installers.
printf '%s\n' "$version" > "$stage/latest"
cp install/install.sh install/install.ps1 "$stage/"
chmod 755 "$stage"
mv "$stage" "$base/$version"
printf '%s\n' "$base/$version"
