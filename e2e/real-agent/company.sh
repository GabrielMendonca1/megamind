#!/bin/sh
# Two real Agents on two computers of one company, a real server and two real mm:
# one starts the other through the company and hears how it ended. Only the model
# is scripted. AGENT_REPO is a checkout of the Agent (see results.mjs).
set -eu
cd "$(dirname "$0")/../directory"
export GOTOOLCHAIN="${GOTOOLCHAIN:-go1.26.3}"
exec python3 -B ../real-agent/company.py
