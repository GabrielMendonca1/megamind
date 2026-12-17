#!/usr/bin/env bash
# Contract probe against a real assistant template (frente 7), read-only:
#   installer/tests/probe-assistant.sh path/to/control/web/setup/megamind.sh [mode]
# Renders placeholders with dummy values, runs it with MEGAMIND_SETUP_CHECK=1
# in a throwaway HOME with a minimal PATH and prints the screen the app would
# show. Exit 1 when the result would be "não confirmado" (contract mismatch).
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
template=${1:?template}; mode=${2:-completo}
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
sed -e "s|@SITE@|https://megamind.example.com|g" -e "s|@MODE@|$mode|g" -e "s|@AGENT_TAG@|v0.0.0|g" -e "s|@DESKTOP_VERSION@|0.0.0|g" -e "s|@MM_MIN@|0.0.0|g" \
    -e "s|@DESKTOP_URL@|https://megamind.example.com/app-releases/x|g" -e "s|@[A-Z_]*_SHA@|$(printf '0%.0s' {1..64})|g" "$template" >"$tmp/assistente.sh"
! grep -q '@[A-Z_]*@' "$tmp/assistente.sh" || { echo 'placeholder não renderizado'; exit 1; }
swiftc -swift-version 5 -O -target arm64-apple-macos13.0 "$root/macos/Sources/Core.swift" "$root/macos/Tests/main.swift" -o "$tmp/probe"
"$tmp/probe" "$root" --probe "$tmp/assistente.sh" "$mode"
