#!/usr/bin/env bash
# Runs the Megamind contract tests against the real hub binary.
#
#   bash contract/run.sh            build the hub, then test
#   MEGAMIND_CONTRACT_BIN=/path/to/hub bash contract/run.sh   reuse a built binary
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
  echo "contract: building hub" >&2
  (cd "$server" && go build -o "$build_dir/hub" ./internal/cmd/hub)
  export MEGAMIND_CONTRACT_BIN="$build_dir/hub"
fi

cd "$root/contract/tests"
bun test "$@"
