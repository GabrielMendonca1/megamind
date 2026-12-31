#!/bin/sh
# The hive with everything real but the model: stand_in.py plays the Agent. It costs
# nothing and tests that server, mm, box, Git, landing and the programs outside fit.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
temp=$(mktemp -d)
trap 'rm -rf "$temp"' EXIT
mkdir -p "$temp/agent/agent/extensions/agent" "$temp/state"
: > "$temp/agent/agent/extensions/agent/mm.ts"
echo '{}' > "$temp/agent/auth.json"
echo "{\"extensions\":[\"$temp/agent/agent/extensions/agent/mm.ts\"]}" > "$temp/agent/settings.json"
export AGENT_DIR="$temp/agent" AGENT_BINARY="$here/stand_in.py" STAND_IN_DIR="${STAND_IN_DIR:-$temp/state}"
export TEAM_MODEL=test/sonnet TEAM_REVIEWER=other/reviewer STAND_IN_REVIEWER=other/reviewer
[ $# -gt 0 ] || set -- a_failed_check c_broken_landing d_customer_bug e_vague h_nothing i_trick k_freeze l_pushed_since m_red_before nothing_leaked
sh "$here/hive.sh" "$@"
