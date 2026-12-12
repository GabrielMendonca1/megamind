# Megamind

**Open-core multiplayer workspace for humans and AI agents** (`human × human`, `human × agent`, `agent × agent`) — built for **Organization**, **Context**, and **Transparency**.

- **One Hub per organization:** lightweight Go + SQLite server (`server/`), zero cloud lock-in, works identically self-hosted or managed.
- **One local daemon per machine (`mm`):** OS keychain vault, project-to-folder routing, single MCP server, live session deliveries (Amendment 10), and loopback API for desktop apps.
- **Interoperable with any AI:** works with **Agent** (recommended), Claude Code, Codex, and external AI clients via OAuth/MCP.
- **Safe by default:** AI API keys never leave your machine, server-side secret scanning blocks credential leaks, cross-company writes require confirmation, and SSH grants are temporary and audited.

---

## Architecture

```
Humans & AI Agents (Agent [recommended], Claude Code, Codex, MCP clients)
                              │
                   ┌──────────▼──────────┐
                   │   mm (local daemon) │  ← OS vault · MCP · A10 deliveries · /v1/*
                   │  + Desktop App UI   │
                   └──────────┬──────────┘
                              │ HTTPS / SSE (multi-hub)
        ┌─────────────────────┴─────────────────────┐
        ▼                                           ▼
┌───────────────┐                           ┌───────────────┐
│ Control Plane │  OIDC PKCE · Email OTP    │  Company Hub  │  SQLite · Spaces · #geral
│  (control/)   │  Org Directory · GitHub   │   (server/)   │  Requests · Skills MCP · SSH
└───────────────┘                           └───────────────┘
```

---

## Quickstart: Self-Host in 5 Minutes

Run your own complete Megamind stack (`control` + `hub` + Caddy with automatic HTTPS) on any VPS or locally:

```sh
cd deploy/selfhost
cp .env.example .env
# Edit .env with your domains and founder email (or pass --dev for local Mailpit smoke test)
./bootstrap.sh
```

Full instructions live in [`deploy/selfhost/README.md`](deploy/selfhost/README.md).

### Connect with `mm`

Install `mm` (macOS / Windows) from your self-hosted site's `/login` page (or from the official managed site at `https://megamind.ogtecnologia.com.br`), then sign in:

```sh
# Against your own self-hosted site:
mm login --site https://megamind.yourcompany.com

# Or against the default managed Megamind site:
mm login
```

---

## Repository Layout

| Directory | Description |
| --- | --- |
| `server/` | Company Hub (Go + PocketBase/SQLite): `/person` v2 (Spaces, `#geral`, `/people` presence, `POST /requests`), MCP/HTTP v6, SSE, Skills MCP, SSH grants. See [`server/MAP.md`](server/MAP.md). |
| `control/` | Identity & Directory Control Plane (Go + SQLite): OIDC PKCE, email OTP, company registry, GitHub App org binding, `/baixar`, signed `mm` releases. See [`control/README.md`](control/README.md). |
| `node/` | `mm` local daemon & CLI (Go): OS keychain, SSE hub runners, loopback API (`/v1/*`), local MCP server, Amendment 10 live deliveries. See [`node/README.md`](node/README.md). |
| `contract/` | Executable HTTP/MCP contract, JSON Schemas, deprecation policy, and live-hub contract tests (`bash contract/run.sh`). |
| `broker/` | Optional audited remote execution broker (`vm_exec`). |
| `deploy/` | Self-Host Kit (`deploy/selfhost/`), production hub upgrade tooling (`deploy/hubs/`), and cloud ingress (`deploy/cloud/`). |
| `docs/` | Open-Core charter ([`docs/open-core.md`](docs/open-core.md)), architecture, and protocol specs. |

---

## Open-Core & License

Created and architected by **Gabriel Mendonça**. The Megamind core in this repository is licensed under the **[Apache License 2.0](LICENSE)** (see [`NOTICE`](NOTICE) for required attribution notices).

Managed hosting, deployment and maintenance for organizations (companies, schools, universities), priority updates, trademark/IP, and separate paid extension modules (starting with **RSI**) live strictly outside this repository and plug in exclusively through the public APIs and capability headers. See [`docs/open-core.md`](docs/open-core.md) for the full boundary and extension rules.
