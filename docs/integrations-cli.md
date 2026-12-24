# mm integrations: contract v1

One place to see and connect everything Megamind connects on this computer.
The CLI owns the logic; the Desktop only mirrors it (reads `--json`, runs
`connect`/`disconnect`, shows the texts as given).

```
mm integrations [--json]                       list, in display order
mm integrations connect <name> [--json] [--no-wait]
mm integrations disconnect <name> [--json]
```

Names, in display order: `agents` (personal agents: how to connect one), one
`agent-<id>` for each connected agent, `claude-code`, `codex`, `gemini`,
`antigravity`, `muse`, `pi`. `disconnect` also takes an agent's own name when only
one has it. When the account has several servers there is one `agents` row for each
(the others are `agents@<server>`, with their own address), and an agent is
`agent-<id>@<server>`: two servers may use the same id. `duet` means the agent at Claude's address. `mm setup` keeps working and does the same as
`connect` for the MCP clients. Old forms still accepted: `mm integrations duet`, `mm integrations codex --install` (= `connect codex`).

## List (`mm integrations --json`)

```json
{
  "version": 1,
  "integrations": [
    {
      "name": "agents",
      "title": "Agentes pessoais",
      "state": "connected",
      "summary": "2 conectado(s): Claude e Muse.",
      "details": [],
      "actions": ["connect"],
      "url": "https://megamind.acme.com/mcp"
    },
    {
      "name": "agent-4mR0q2vJxw8m1cVYw0bN3A",
      "title": "Muse",
      "state": "connected",
      "summary": "Age como você em Acme e suas sessões pessoais.",
      "details": ["Quem recebe o acesso: muse.example (o nome é o que o agente informou)", "Conectado em 23/12/2026 09:12 · usado por último: 23/12/2026 11:40"],
      "actions": ["disconnect"]
    },
    {
      "name": "codex",
      "title": "Codex",
      "state": "not_connected",
      "summary": "Não conectado.",
      "details": ["~/.codex/config.toml", "~/.codex/hooks.json"],
      "actions": ["connect"]
    }
  ]
}
```

The list also carries `account` (the Megamind account, see
[conta.md](conta.md)): `state` (`connected`, `signed_out`, `none`,
`signing_in`), `name`, `email`, `site`, `summary` (pt-BR line, without the
command), `next` (exact command, e.g. `mm login`), `actions` (`["login"]` when the person must sign
in: the Desktop's Entrar runs `mm login`), `companies` (`slug`, `name`,
`state`, and `server` when there are several), `readiness` (the `mm doctor` state) and `daemon`. While the account
is not `connected`, `agents` is `unavailable` with no actions.

| field | meaning |
|---|---|
| `version` | `1`. New fields may be added; existing ones keep their meaning. |
| `name` | id used by `connect`/`disconnect`. |
| `title` | display name. |
| `state` | `connected`, `partial` (some part missing, or written for another mm binary; `connect` fixes it), `not_connected`, `pending` (only in a `connect` answer: waiting for the person to finish elsewhere), `unavailable` (the app/CLI is not on this computer, or mm cannot answer), `error`. |
| `summary` | one short line, pt-BR, ready to show. |
| `details` | optional extra lines, pt-BR (per company, files). |
| `actions` | buttons to offer, subset of `connect`, `disconnect`. Empty: nothing to do. |
| `url` | optional, text to show as copyable (the address to connect an agent). |

## connect / disconnect (`--json`)

```json
{"version": 1, "name": "agents", "state": "pending", "message": "Endereço do conector copiado. No agente, adicione um conector MCP com o nome Megamind e o endereço https://megamind.acme.com/mcp. O navegador abre o Megamind: confira quem pede, escolha o que ele alcança e conecte."}
```

Exit 0 when the action was done (or nothing was needed). On failure: exit
code ≠ 0, a short line on stderr and the same JSON with `state: "error"` on
stdout.

Personal agents (Claude's Duet, Muse, Dots, any client that speaks MCP with OAuth):
- `connect agents` copies the address and, in a terminal, waits (up to 10 min,
  Ctrl-C to stop) until a new agent appears, then prints its name. With `--json`
  or `--no-wait` it answers `pending`; the app re-reads
  `mm integrations --json` every few seconds until there is a new `agent-…` row
  (or gives up after ~3 min). `connect duet` also opens Claude Duet, and does
  nothing when it is already connected.
- Approving on the server's page is the consent: nothing to renew.
- `disconnect <agent>` ends that one agent. The others stay.

MCP clients (`claude-code`, `codex`, `gemini`, `antigravity`, `muse`):
`connect` writes the `megamind` MCP entry and the delivery hooks (with a
backup of each file it changes); `disconnect` removes only what is ours.
`pi` (Agent) finds mm by itself: no actions.

The configuration points at the mm that ran `connect` (symlinks resolved).
Callers (the Desktop) must run the mm on the person's PATH
(`~/.local/bin/mm`), not a private copy, or every client turns `partial`.

The daemon side: `GET /v1/integrations/agents` (address, agents) and
`DELETE /v1/integrations/agents/{id}` on the local API; they are the server's
`/api/me/agents`. With several servers the answer has `others`, one list per
server, and the DELETE takes `?server=<address>`.
