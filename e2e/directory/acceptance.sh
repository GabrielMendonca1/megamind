#!/bin/sh
set -eu
cd "$(dirname "$0")"
export GOTOOLCHAIN="${GOTOOLCHAIN:-go1.26.3}"
exec python3 -B acceptance.py
