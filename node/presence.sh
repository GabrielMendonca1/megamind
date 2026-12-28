#!/bin/sh
# Builds the helper that asks for a fingerprint (internal/presence) into the folder
# mm embeds, for both kinds of Mac. Needs macOS with its command line tools; an mm
# built without it sends people to the browser to approve.
set -eu
cd "$(dirname "$0")/internal/presence/helper"
[ "$(uname)" = Darwin ] || { echo 'presence.sh: not macOS, so mm is built without Touch ID' >&2; exit 0; }
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
for arch in arm64 x86_64; do
	xcrun swiftc -O -target "$arch-apple-macos12" -o "$tmp/$arch" presence.swift
done
lipo -create -output "$tmp/presence" "$tmp/arm64" "$tmp/x86_64"
codesign --force --sign - "$tmp/presence"
mv "$tmp/presence" presence.bin
