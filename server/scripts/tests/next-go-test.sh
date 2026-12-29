#!/usr/bin/env bash
# The server under what the next Go turns on by itself (encoding/json v2, Go 1.27).
# With it PocketBase overflows the stack when a company is first opened. A build
# with it either stops and says the way out, or gives a server that opens one.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."
out=$(mktemp "${TMPDIR:-/tmp}/megamind-next-go.XXXXXX")
trap 'rm -f "$out"' EXIT
export GOTOOLCHAIN="${GOTOOLCHAIN:-go1.26.3}" GOEXPERIMENT=jsonv2
if go build -o /dev/null ./cmd/megamind 2>"$out"; then
  # This test opens a company; -v shows that it ran.
  if go test -tags=testing -count=1 -v -run '^TestMembersGetNamesThatDoNotRunOut$' ./internal/megamind >"$out" 2>&1 &&
    grep -q '^--- PASS: TestMembersGetNamesThatDoNotRunOut' "$out"; then
    echo "next-go: the server opens a company with encoding/json v2"
    exit 0
  fi
  echo "next-go: a server built with encoding/json v2 does not open a company:" >&2
elif grep -q 'GOEXPERIMENT=nojsonv2' "$out"; then
  echo "next-go: the build stops and says the way out"
  exit 0
fi
head -c 2000 "$out" >&2
exit 1
