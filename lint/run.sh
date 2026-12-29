#!/usr/bin/env bash
# Tests the rules, then checks every Go module with them.
set -euo pipefail
cd "$(dirname "$0")"
export GOTOOLCHAIN="${GOTOOLCHAIN:-go1.26.3}"
go vet ./...
go test ./...
tool=$(mktemp -d)/megamind-lint
trap 'rm -rf "$(dirname "$tool")"' EXIT
go build -o "$tool" .
go build -o "$(dirname "$tool")/deadcode" golang.org/x/tools/cmd/deadcode
go build -o "$(dirname "$tool")/unreached" ./cmd/unreached
status=0
for mod in server node website installer; do
  # node ships for these systems; its files for one are not built for another.
  systems=$(go env GOOS)
  [[ $mod == node ]] && systems="darwin windows linux"
  tags=
  [[ $mod == server ]] && tags=testing
  for os in $systems; do
    echo "lint: $mod ($os)"
    (cd "../$mod" && GOOS=$os CGO_ENABLED=0 go vet -tags="$tags" -vettool="$tool" ./...) || status=1
    programs=./...
    [[ $mod == node ]] && programs=./cmd/mm # the others are fixtures
    (cd "../$mod" && GOOS=$os CGO_ENABLED=0 "$(dirname "$tool")/unreached" "$(dirname "$tool")/deadcode" "$programs") || status=1
  done
done
exit $status
