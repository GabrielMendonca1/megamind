# Personal area

Sessions in folders outside every company project (for example
`~/Projects/agent`) are personal. They are a category of their own, isolated
per account, kept in the accounts of the server (`server.db`), never in a
company's file.

## Pieces

| Piece | Role |
| --- | --- |
| accounts (`server/internal/account/personal.go`) | `/api/me/personal`: per-account snapshot of each computer's personal sessions and a command queue (read, send, start, stop, spaces) with long polls. |
| personal agents (`server/internal/account/agents_personal.go`) | The `pessoal_*` tools of the server's MCP address, for the agents the person gave their personal sessions ([one-server.md](one-server.md#personal-agents)). |
| mm | Reports its personal sessions to one server, the one the person chose with `mm home` (none until then: [client-daemon.md](client-daemon.md#servers-of-an-account)), every 20 s (or on change) and takes the owner's commands: read the conversation, send as the owner (queued as the user's own input), start (Desktop first, headless Pi otherwise), stop (Desktop tab, or an Agent mm launched). |
| mm → company | A personal session never registers in a company. Its calls carry the device's personal identity (`sha256("megamind-mcp-personal:" + device_id)` as a UUID), which the company keeps as an implicit `mcp` row: labelled as the owner's agent, never as the person at the desktop; not listed, not addressable, not routed to. Presence and inbox tools are refused. |
| mm CLI / Desktop | `mm integrations` (contract in [integrations-cli.md](integrations-cli.md)), mirrored by the Desktop: the personal agents, connect and disconnect one; Claude Code, Codex, Gemini, Antigravity and Muse Code as MCP clients of mm; Pi. |

## The owner speaking

What a personal agent sends to the owner's own sessions reads as the owner:
"message from you (the owner)" in a personal session, "message from <handle>
[person]" in a company's. That includes the first message of a session the agent
opens: the server attests it (`owner_input` on the command), and mm believes only
that. The consent page tells the person so. Which connection sent it stays
stored.

Connecting is the consent. It has no expiry while it is used, and ends when the
person disconnects that agent.

## Events

What happens to the personal sessions is a log of 7 days
(`personal_events.go`). Agents read it with MCP Events next to the companies'
logs, or with the tool `aguardar_evento`.
