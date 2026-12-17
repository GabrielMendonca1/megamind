# mm integrations: contract v1

One place to see and connect everything Megamind connects on this computer.
The CLI owns the logic; the Desktop only mirrors it (reads `--json`, runs
`connect`/`disconnect`, shows the texts as given).

```
mm integrations [--json]                       list, in display order
mm integrations connect <name> [--json] [--no-wait]
mm integrations disconnect <name> [--json]
```

Names, in display order: `duet`, `claude-code`, `codex`, `gemini`,
`antigravity`, `muse`, `pi`. `mm setup` keeps working and does the same as
`connect` for the MCP clients. Old forms still accepted: `mm integrations duet`
(shows Duet), `mm integrations codex --install` (= `connect codex`).

## List (`mm integrations --json`)

```json
{
  "version": 1,
  "integrations": [
    {
      "name": "duet",
      "title": "Duet",
      "state": "connected",
      "summary": "Conectado: o Duet age como você em Omni e ARCA.",
      "details": ["Omni: conectado", "ARCA: conectado"],
      "actions": ["disconnect"],
      "url": "https://mainframe.ogtecnologia.com.br/megamind/mcp"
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
`state`), `readiness` (the `mm doctor` state) and `daemon`. While the account
is not `connected`, `duet` is `unavailable` with no actions.

| field | meaning |
|---|---|
| `version` | `1`. New fields may be added; existing ones keep their meaning. |
| `name` | id used by `connect`/`disconnect`. |
| `title` | display name. |
| `state` | `connected`, `partial` (some part missing, or written for another mm binary; `connect` fixes it), `not_connected`, `pending` (only in a `connect` answer: waiting for the person to finish elsewhere), `unavailable` (the app/CLI is not on this computer, or mm cannot answer), `error`. |
| `summary` | one short line, pt-BR, ready to show. |
| `details` | optional extra lines, pt-BR (per company, files). |
| `actions` | buttons to offer, subset of `connect`, `disconnect`. Empty: nothing to do. |
| `url` | optional, text to show as copyable (Duet connector address). |

## connect / disconnect (`--json`)

```json
{"version": 1, "name": "duet", "state": "pending", "message": "Endereço copiado. No Duet: Settings > Connectors > Add custom connector, cole e entre com sua conta."}
```

Exit 0 when the action was done (or nothing was needed). On failure: exit
code ≠ 0, a short line on stderr and the same JSON with `state: "error"` on
stdout.

Duet:
- `connect duet` already connected: confirms the state and does nothing else.
- Otherwise it copies the connector address, opens Claude Duet and, in a
  terminal, waits (up to 10 min, Ctrl-C to stop) until the link appears,
  then prints "conectado". With `--json` or `--no-wait` it does not wait:
  it answers `pending`; the app re-reads `mm integrations --json` every few
  seconds until `duet` is `connected` (or gives up after ~3 min).
- Connecting the Duet (OAuth with the owner's own login) is the consent: no
  separate permission page, no expiry, nothing to renew.
- `disconnect duet` revokes the owner grant and the link in every company.

MCP clients (`claude-code`, `codex`, `gemini`, `antigravity`, `muse`):
`connect` writes the `megamind` MCP entry and the delivery hooks (with a
backup of each file it changes); `disconnect` removes only what is ours.
`pi` (Agent) finds mm by itself: no actions.

The configuration points at the mm that ran `connect` (symlinks resolved).
Callers (the Desktop) must run the mm on the person's PATH
(`~/.local/bin/mm`), not a private copy, or every client turns `partial`.

The daemon side: `GET /v1/integrations/duet` (companies, account) and
`DELETE /v1/integrations/duet` (revoke) on the local API; they read and
revoke `/me/operator-grants` on each hub and `/api/me/personal/duet` on the
site.
