# End-to-end tests

**Offline, with the real binaries.** No account, credential or outside address is
used. See [`directory/README.md`](directory/README.md).

| Command | What |
|---|---|
| `e2e/directory/acceptance.sh` | A team with only Megamind: one server, two people, install, messages, restart, update |
| `e2e/directory/upgrade.sh` | A real mm 0.5.0 stays signed in through its update |
| `e2e/directory/guarantees.sh` | The owner's guarantees G1–G6 |
| `e2e/directory/run.sh` | Companies, invitations, removal, personal agents, VM commands |
| `e2e/directory/mm.sh` | mm against two companies |
| `python3 -B e2e/mcp-eval/run.py --surface v8 --out <file>` | The MCP tools, as an agent uses them |

`contract/run.sh` checks the public contract against the real server.

**With real clients, by hand.**

- `MEGAMIND_PROD_SMOKE=1 MEGAMIND_AGENT_TOKEN=<OAuth access token> bash e2e/prod-matrix.sh`
  runs every client against both production companies: a personal agent by
  OAuth, Pi in a project, in a company pane and in a personal pane, Claude Code
  through the ARCA MCP, and the Desktop's accept route. It covers who, read
  views, sends, request → accept → delivery → reply, and Tasks. Person items go
  only to @gabriel and reach a synthetic Pi that pins the inbox; synthetic
  sessions are closed at the end; matrix Tasks stay on the board as done.
  Results go to `e2e/out/prod-matrix.json`. `MATRIX_COMPANIES=arca` limits it.
  `bun test e2e/prod-matrix.test.ts` checks what it may touch.
- `bun e2e/reply-route-smoke.ts` checks, with three tokens, that the reply to a
  closed connector session goes back to it and to no other session.
- `bun e2e/claude-code.ts` runs the real Claude Code, with this computer's login,
  against a temporary local server.

## Real Agents

`real-agent/results.mjs` (one computer) and `real-agent/company.sh` (two computers of
one company, through a real server) run the real Agent and a real mm in a temporary
home. Only the model is scripted: no account, no network. `AGENT_REPO` is a checkout
of the Agent; Pi comes from its installed store, so they do not run in CI.

`real-agent/teams.sh` is the acceptance of [teams](../docs/design/teams.md) with **real
models**: it uses the Agent login of this computer and costs about two dollars, so it is
run by hand. It keeps the transcripts and every report in `OUT`. Name steps to run only
those: `teams.sh fix restart`.
