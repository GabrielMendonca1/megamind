# Personal area and the Duet

Sessions in folders outside every company project (for example
`~/Projects/agent`) are personal. They are a category of their own, isolated
per account, kept on the Megamind site (control) under the same login as the
companies. Company hubs never see them.

## Pieces

| Piece | Role |
| --- | --- |
| control | `/api/me/personal`: per-account snapshot of each computer's personal sessions and a command queue (`read`, `send`, `start`, `stop`) with long polls. OAuth client `megamind-broker` (`CONTROL_BROKER_REDIRECTS`) whose tokens reach only the owner routes. |
| mm | Reports its personal sessions every 20 s (or on change) and takes the owner's commands: read the conversation, send as the owner (queued as the user's own input), start (Desktop first, headless Pi otherwise), stop (Desktop tab, or an Agent mm launched). |
| mm → company hub | A personal session never registers on a company hub. Its calls carry the device's personal identity (`sha256("megamind-mcp-personal:" + device_id)` as a UUID), which the hub keeps as an implicit `mcp` row: labelled as the owner's agent, never as the person at the desktop; not listed, not addressable, not routed to. Presence and inbox tools are refused. |
| broker | "Conta Megamind" link on the Megamind connector and the `pessoal_*` tools. |
| hub | `spaces`, `space_read`, `space_post`, `space_join`, `space_leave` for OAuth clients with the owner grant (the person's own rules apply). |
| mm CLI / Desktop | `mm integrations` and the Desktop "Megamind: integrations" dialog: Duet connector steps, owner permission per company with its expiry and renewal link, Codex and Muse Code as MCP clients of mm. |

## Owner grant renewal

The owner grant lasts 90 days. `mm integrations duet` shows each company's
state and `--renew` opens `<hub origin>/static/owner-consent`, where the person
approves the Megamind broker again. Only the person can do it, in the browser.

## MCP Events (SEP-3415), later

Today only the Claude Code CLI consumes MCP events; the Duet connectors do not.
The design is ready to switch on without changing the data path:

- The broker already relays per-hub events on `/events` for the hubs; the
  personal area would add `GET /api/me/personal/events` on the site, a stream
  of `personal.session` (snapshot changed) and `personal.command` (result
  ready) for the account, fed by the same in-process bus the long polls use.
- The broker would announce `capabilities.experimental.events` only when the
  client declares support in `initialize`, subscribe per grant upstream, and
  forward `notifications/events` with company-prefixed ids. Without support,
  nothing changes: tools and polls stay the contract.
