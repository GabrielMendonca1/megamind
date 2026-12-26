#!/bin/sh
# The unit tests under the race detector: ./race.sh ./... (any go test flags).
#
# On macOS a child of a -race binary can hang between fork and exec. It then spins on a
# whole core for good and holds the test's output open. Each test binary runs through this
# script, which ends every process of that binary once the binary itself is done.
set -u
if [ "${MM_RACE_EXEC:-}" = 1 ]; then
    unset MM_RACE_EXEC
    binary=$1
    trap 'pkill -9 -f "^$binary "; exit 143' TERM INT HUP
    "$@" &
    wait $!
    code=$?
    pkill -9 -f "^$binary " && echo "race.sh: ended a hung child of $binary" >&2
    exit $code
fi
self=$(cd "$(dirname "$0")" && pwd)/race.sh
cd "$(dirname "$0")" || exit 1
export GOTOOLCHAIN=go1.26.3 MM_RACE_EXEC=1
exec go test -race -exec "$self" "$@"
