#!/bin/sh
# Teams with real Agents and real models: a real server and mm in a temporary
# home. It spends a few dollars of the Agent login of this computer (AGENT_DIR,
# default ~/.agent), so it is run by hand. Transcripts and reports go to OUT.
set -eu
cd "$(dirname "$0")/../directory"
export GOTOOLCHAIN="${GOTOOLCHAIN:-go1.26.3}"
exec python3 -B ../real-agent/teams.py "$@"
