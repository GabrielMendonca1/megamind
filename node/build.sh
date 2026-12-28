#!/bin/sh
# Cross-compiles mm for the supported systems into node/dist/<os>-<arch>/.
# MM_TAGS=testing builds the test-only variant (it honours MEGAMIND_TEST_CA)
# into node/dist-testing/ instead; release builds never set it.
set -eu
cd "$(dirname "$0")"
export GOTOOLCHAIN="${GOTOOLCHAIN:-go1.26.3}" CGO_ENABLED=0
version="${MM_VERSION:-$(git describe --always --dirty 2>/dev/null || echo dev)}"
tags="${MM_TAGS:-}"
dist=dist
[ -n "$tags" ] && dist="dist-$tags"
rm -rf "$dist"
./presence.sh
for target in darwin/arm64 windows/amd64 linux/amd64 linux/arm64; do
	os=${target%/*} arch=${target#*/}
	out="$dist/$os-$arch/mm"
	[ "$os" = windows ] && out="$out.exe"
	GOOS=$os GOARCH=$arch go build -trimpath -tags "$tags" -ldflags "-s -w -X megamind/node/internal/engine.Version=$version" -o "$out" ./cmd/mm
	echo "$out"
done
