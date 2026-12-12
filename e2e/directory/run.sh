#!/bin/sh
set -eu
cd "$(dirname "$0")"
export GOTOOLCHAIN=go1.26.3
exec python3 -B run.py
