# Megamind

[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)
[![Release](https://img.shields.io/github/v/release/GabrielMendonca1/megamind?label=mm%20release)](https://github.com/GabrielMendonca1/megamind/releases)

**Open-core multiplayer workspace for humans and AI agents** (`human × human`, `human × agent`, `agent × agent`) — built for **Organization**, **Context**, and **Transparency**.

Created and architected by **Gabriel Mendonça**.

- **One Hub per organization (`server/`):** lightweight Go + SQLite server, zero cloud lock-in, identical self-hosted or managed.
- **One local daemon per machine (`mm`):** OS keychain vault, project-to-folder routing, local MCP server (with `list_spaces`, `space_read`, `list_sessions`), Amendment 10 live deliveries, and loopback API for desktop apps.
- **Temporary Multiplayer (`Space Pass`):** invite external collaborators into a single Space with TTL (`2h / 1d / 7d`), single-use invite exchange (`mm join <url>`), strict hub-side isolation, instant revocation (`410 guest_expired`), and inbox-only prompt-injection defense (guest requests never auto-spawn local agents).
- **One account:** the Megamind account, the same as the site. `mm login` is the only place to sign in; companies, devices, the personal area and integrations come from it, and `mm` shows it in one line with the next step. See [docs/conta.md](docs/conta.md).
- **Interoperable with any AI:** works with **Agent** (recommended), Claude Code, Claude Desktop, Codex, and MCP/OAuth clients.
- **Safe by default:** AI API keys never leave your machine, server-side secret scanning blocks credential leaks, cross-company writes require confirmation, and SSH grants are temporary and audited.

---

## Architecture

```mermaid
flowchart TB
    subgraph Machine["Developer Machine"]
        AI["AI Clients<br/>Agent (recommended) · Claude · Codex"]
        App["Desktop App / CLI"]
        MM["mm Local Daemon<br/>OS Vault · MCP · A10 Live Delivery · /v1/*"]
        AI <-->|MCP stdio| MM
        App <-->|Loopback HTTP/SSE| MM
    end

    subgraph Org["Organization Stack (Self-Hosted or Managed Cloud)"]
        Control["Control Plane (control/)<br/>OIDC PKCE · Email OTP · Org Directory · GitHub App"]
        Hub["Company Hub (server/)<br/>SQLite · Spaces · #geral · Space Pass · Requests · Skills MCP"]
    end

    subgraph Commercial["Optional Out-of-Process Commercial Modules"]
        RSI["RSI & Future Paid Modules<br/>Public API + Capability Headers + 501 fallback"]
    end

    MM <-->|HTTPS OIDC| Control
    MM <-->|HTTPS / SSE Multi-Hub| Hub
    Hub -.->|Public APIs only| RSI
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

Install `mm` (macOS / Windows) from your self-hosted site's `/login` page, from [GitHub Releases](https://github.com/GabrielMendonca1/megamind/releases), or from the managed Megamind Cloud at `https://megamind.ogtecnologia.com.br`:

```sh
# Sign in to your own self-hosted site:
mm login --site https://megamind.yourcompany.com

# Or sign in to the managed Megamind Cloud:
mm login

# Join an external organization's Space with a temporary Space Pass:
mm join "https://hub.example.com/api/acme/person/passes/exchange?token=mm_invite_..."
mm leave acme-guest
```

---

## Repository Layout

| Directory | Description |
| --- | --- |
| `server/` | Company Hub (Go + PocketBase/SQLite): `/person` v2 (Spaces, `#geral`, `/people` presence, `POST /requests`, `Space Pass`), MCP/HTTP v6, SSE, Skills MCP, SSH grants. See [`server/MAP.md`](server/MAP.md). |
| `control/` | Identity & Directory Control Plane (Go + SQLite): OIDC PKCE, email OTP, company registry, GitHub App org binding, `/baixar`, signed `mm` releases. See [`control/README.md`](control/README.md). |
| `node/` | `mm` local daemon & CLI (Go): OS keychain, SSE hub runners, multi-hub unique slugs, `mm join`/`leave`, loopback API (`/v1/*`), local MCP server (`list_spaces`, `space_read`, `list_sessions`), Amendment 10 live deliveries. See [`node/README.md`](node/README.md). |
| `contract/` | Executable HTTP/MCP contract, JSON Schemas, deprecation policy, and live-hub contract tests (`bash contract/run.sh`). |
| `broker/` | Optional audited remote execution broker (`vm_exec`). |
| `deploy/selfhost/` | 5-minute Docker Compose + Caddy Self-Host Kit (`control + hub + HTTPS`). |
| `docs/` | Open-Core charter ([`docs/open-core.md`](docs/open-core.md)), commercial module interface ([`docs/commercial-modules.md`](docs/commercial-modules.md)), architecture, and protocol specs. |

---

## Open-Core, Managed Cloud & License

Created and architected by **Gabriel Mendonça**. The Megamind core in this repository is licensed under the **[Apache License 2.0](LICENSE)** (see [`NOTICE`](NOTICE) for required attribution notices).

- **Self-Hosted (Apache 2.0, free forever):** full Hub, Control Plane, `mm` daemon, Spaces, `#geral`, `Space Pass`, Skills MCP, live deliveries, and secret scanning.
- **Managed Megamind Cloud & Commercial Modules:** turnkey hosting, deployment, maintenance, and **priority updates** for companies, schools, and universities — plus separate out-of-process paid extension modules (starting with **RSI**) plugged in exclusively through public APIs and capability headers.

See [`docs/open-core.md`](docs/open-core.md) and [`docs/commercial-modules.md`](docs/commercial-modules.md) for the exact boundaries and extension contract.
