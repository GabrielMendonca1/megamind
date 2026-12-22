#!/usr/bin/env bash
# Runs the Megamind contract tests against the real server.
#
#   bash contract/run.sh            build the server, then test
#   MEGAMIND_CONTRACT_BIN=/path/to/megamind bash contract/run.sh   reuse a built binary
#
# Needs Go (GOTOOLCHAIN defaults to go1.26.3, as in CI) and bun (test runner).
# Runs offline once the Go module cache is present.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
server="$root/server"
export GOTOOLCHAIN="${GOTOOLCHAIN:-go1.26.3}"

if [[ -z "${MEGAMIND_CONTRACT_BIN:-}" ]]; then
  build_dir="$(mktemp -d "${TMPDIR:-/tmp}/megamind-contract-bin.XXXXXX")"
  trap 'rm -rf "$build_dir"' EXIT
  echo "contract: building the server" >&2
  (cd "$server" && go build -o "$build_dir/megamind" ./cmd/megamind)
  export MEGAMIND_CONTRACT_BIN="$build_dir/megamind"
fi

cd "$root/contract/tests"
bun test "$@"
