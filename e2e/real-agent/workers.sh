#!/bin/sh
# Workers with a real Agent in a real terminal: a person hands work off in plain
# words, corrects it, closes the terminal and goes on in another. A real server,
# mm and models in a temporary home; it spends a few dollars of the Agent login of
# this computer (AGENT_DIR, default ~/.agent), so it is run by hand. Needs tmux.
# AGENT_REPO is a checkout of Agent to talk to; without it, the installed one.
# Screens, sessions and what the server stored go to OUT.
set -eu
cd "$(dirname "$0")/../directory"
export GOTOOLCHAIN="${GOTOOLCHAIN:-go1.26.3}"
exec python3 -B ../real-agent/workers.py "$@"
