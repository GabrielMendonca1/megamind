#!/bin/sh
# Copies the site's look (server/internal/account/web) into the broker.
# The broker is its own Go module and go:embed cannot reach ../server, so these
# files are verbatim copies; TestWebMatchesSite fails when they drift.
# Run from anywhere: broker/web/sync.sh
set -eu
here=$(cd "$(dirname "$0")" && pwd)
site=$here/../../server/internal/account/web
for f in layout.html assets/site.css assets/grain.png assets/between.svg assets/fila.svg assets/fila-branca.svg assets/omni.svg assets/arca.svg; do
	cp "$site/$f" "$here/site/$f"
done
