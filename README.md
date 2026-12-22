# Megamind

[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)
[![Release](https://img.shields.io/github/v/release/GabrielMendonca1/megamind?label=mm%20release)](https://github.com/GabrielMendonca1/megamind/releases)

**Open-core multiplayer workspace for humans and AI agents** (`human × human`, `human × agent`, `agent × agent`) — built for **Organization**, **Context**, and **Transparency**.

Created and architected by **Gabriel Mendonça**.

- **One server (`server/`):** one Go program with accounts and companies, each company in its own SQLite file. Self-hosting is running that program; our cloud runs the same one.
- **One local daemon per machine (`mm`):** OS keychain vault, project-to-folder routing, local MCP server (with `list_spaces`, `space_read`, `list_sessions`), Amendment 10 live deliveries, and loopback API for desktop apps.
- **One account per server:** `mm login <address>` is the only place to sign in, and `mm switch` changes between accounts, also of different servers; companies, devices, the personal area and integrations come from it, and `mm` shows it in one line with the next step. See [docs/conta.md](docs/conta.md).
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

    subgraph Org["Your server (self-hosted) or Megamind Cloud"]
        Server["megamind (server/)<br/>Accounts · Members · Invites · Personal sessions"]
        Company["Each company, its own file<br/>Messages · Sessions · Spaces · Projects · MCP"]
        Server --- Company
    end

    subgraph Commercial["Optional Out-of-Process Commercial Modules"]
        RSI["RSI & Future Paid Modules<br/>Public API + Capability Headers + 501 fallback"]
    end

    MM <-->|HTTPS / SSE| Server
    Server -.->|Public APIs only| RSI
```

---

## Host it for your team

On a server with Docker and a DNS record:

```sh
cd deploy/selfhost
cp .env.example .env && $EDITOR .env       # your domain; e-mail is optional
docker compose up -d --build
docker compose exec megamind /megamind company add acme --name "Acme" --owner you@acme.com
```

The last command prints the sign-in link of the first owner, who invites the
others. One container, plus Caddy for https. Details, backup and running it
without Docker: [`deploy/selfhost/README.md`](deploy/selfhost/README.md).

### Connect a computer

`mm` runs on macOS and Windows. The server's `/login` page shows these commands
with its own address:

```sh
curl -fsS https://megamind.acme.com/install.sh | sh
mm login https://megamind.acme.com
```

---

## Repository Layout

| Directory | Description |
| --- | --- |
| `server/` | The server (Go + PocketBase/SQLite): accounts, sign-in, invites, and each company's messages, sessions, Spaces, projects, MCP and SSE. See [`server/README.md`](server/README.md) and the design, [`docs/one-server.md`](docs/one-server.md). |
| `node/` | `mm` local daemon & CLI (Go): OS keychain, live connections to each company, loopback API (`/v1/*`), local MCP server (`list_spaces`, `space_read`, `list_sessions`), Amendment 10 live deliveries. See [`node/README.md`](node/README.md). |
| `contract/` | Executable HTTP/MCP contract, JSON Schemas, deprecation policy, and contract tests against the real server (`bash contract/run.sh`). |
| `broker/` | Optional audited remote execution broker (`vm_exec`). |
| `deploy/selfhost/` | Docker Compose for one server: Megamind and Caddy. |
| `website/` | Our public website, not part of the product: pages, installers, Desktop downloads. |
| `docs/` | Open-Core charter ([`docs/open-core.md`](docs/open-core.md)), commercial module interface ([`docs/commercial-modules.md`](docs/commercial-modules.md)), architecture, and protocol specs. |

---

## Open-Core, Managed Cloud & License

Created and architected by **Gabriel Mendonça**. The Megamind core in this repository is licensed under the **[Apache License 2.0](LICENSE)** (see [`NOTICE`](NOTICE) for required attribution notices).

- **Self-Hosted (Apache 2.0, free forever):** the whole server, the `mm` daemon, Spaces, `#geral`, Skills MCP, live deliveries, and secret scanning.
- **Managed Megamind Cloud & Commercial Modules:** turnkey hosting, deployment, maintenance, and **priority updates** for companies, schools, and universities — plus separate out-of-process paid extension modules (starting with **RSI**) plugged in exclusively through public APIs and capability headers.

See [`docs/open-core.md`](docs/open-core.md) and [`docs/commercial-modules.md`](docs/commercial-modules.md) for the exact boundaries and extension contract.
