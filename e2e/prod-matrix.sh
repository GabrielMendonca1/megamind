#!/usr/bin/env bash
set -euo pipefail
if [[ "${MEGAMIND_PROD_SMOKE:-}" != 1 ]]; then
  echo 'Refusing to run: set MEGAMIND_PROD_SMOKE=1 after authorizing the production matrix.' >&2
  exit 2
fi
cd "$(dirname "${BASH_SOURCE[0]}")"
exec bun prod-matrix.ts "$@"
