#!/bin/sh
# The hive with a real Agent (docs/design/hive.md): 13 planted situations in a made-up
# company, each with one right end. A real server, mm and models in a temporary home;
# GitHub and WhatsApp are programs of the test, and main is a repository made for it.
# It spends some dollars of the Agent login of this computer, so it is run by hand.
# ROUNDS=3 is the test that counts: all 13, three times in a row. Needs tmux.
set -eu
cd "$(dirname "$0")/../directory"
export GOTOOLCHAIN="${GOTOOLCHAIN:-go1.26.3}"
exec python3 -B ../real-agent/hive.py "$@"
