# Personal area and the Duet

Sessions in folders outside every company project (for example
`~/Projects/agent`) are personal. They are a category of their own, isolated
per account, kept in the accounts of the server (`server.db`), never in a
company's file.

## Pieces

| Piece | Role |
| --- | --- |
| accounts (`server/internal/account/personal.go`) | `/api/me/personal`: per-account snapshot of each computer's personal sessions and a command queue (`read_inbox`, `send_message`, `start`, `stop`) with long polls. OAuth client `megamind-broker` (`MEGAMIND_BROKER_REDIRECTS`) whose tokens reach only the owner routes. |
| mm | Reports its personal sessions every 20 s (or on change) and takes the owner's commands: read the conversation, send as the owner (queued as the user's own input), start (Desktop first, headless Pi otherwise), stop (Desktop tab, or an Agent mm launched). |
| mm → company | A personal session never registers in a company. Its calls carry the device's personal identity (`sha256("megamind-mcp-personal:" + device_id)` as a UUID), which the company keeps as an implicit `mcp` row: labelled as the owner's agent, never as the person at the desktop; not listed, not addressable, not routed to. Presence and inbox tools are refused. |
| broker | "Conta Megamind" link on the Megamind connector and the `pessoal_*` tools. |
| company | `spaces`, `space_read`, `space_post`, `space_join`, `space_leave` for OAuth clients with the owner grant (the person's own rules apply). |
| mm CLI / Desktop | `mm integrations` (contract in [integrations-cli.md](integrations-cli.md)), mirrored by the Desktop: the Duet link per company and for the personal area, connect and disconnect; Claude Code, Codex, Gemini, Antigravity and Muse Code as MCP clients of mm; Pi. |

## Owner grant

Connecting the Duet (OAuth with the owner's own account, for each company) is the
consent: the owner grant has no expiry and nothing is renewed. It ends when
the owner disconnects: `mm integrations disconnect duet` revokes the owner
grant in every company (which drops the connector's link with it) and the
account link (`DELETE /api/me/personal/duet`).

## MCP Events (SEP-3415), later

Today only the Claude Code CLI consumes MCP events; the Duet connectors do not.
The design is ready to switch on without changing the data path:

- Companies already stream events (SSE) to mm; the personal area would add `GET /api/me/personal/events`, a stream
  of `personal.session` (snapshot changed) and `personal.command` (result
  ready) for the account, fed by the same in-process bus the long polls use.
- The broker would announce `capabilities.experimental.events` only when the
  client declares support in `initialize`, subscribe per grant upstream, and
  forward `notifications/events` with company-prefixed ids. Without support,
  nothing changes: tools and polls stay the contract.
