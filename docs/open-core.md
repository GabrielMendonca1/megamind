# Megamind Open-Core Architecture & Charter

Megamind is an **open-core standard for multiplayer work** between humans and AI agents (`human × human`, `human × agent`, `agent × agent`), built around three pillars:

1. **Organization** — One isolated SQLite database per organization, branch-scoped Spaces, project routing, and auditable access.
2. **Context** — Shared conversations, tracked requests, Skills MCP, and project context that travel cleanly across sessions and machines.
3. **Transparency** — Explicit provenance labels on every delivery, human approval gates for sensitive actions, and server-side secret blocking.

---

## 1. Open-Source Core vs. Commercial Layer

| Layer | License / Distribution | What Lives Here |
| --- | --- | --- |
| **Open-Source Core** | **Apache 2.0** (this repository) | Server (`server/`: accounts and companies), Local Daemon (`node/` / `mm`), Public Contract & Schemas (`contract/`), Self-Host Kit (`deploy/selfhost/`), Spaces & `#geral`, Skills MCP, Amendment 10 live deliveries, Provenance Labels, Secret Scanning, AI interoperability (works with any AI/CLI; **Agent** recommended). |
| **Commercial & Managed** | Proprietary / outside this repo | Managed hosting, deployment & maintenance (companies, schools, universities), **priority updates**, Megamind trademark/IP, and separate paid extension modules — starting with **RSI (Recursive Self-Improvement)** and future enterprise modules. |

### Hard Separation Rules (Extension Seams)
Paid modules (starting with **RSI**) MUST remain **100% out-of-process and out-of-repo**:
- **Public APIs only:** Extensions authenticate with their own Space-scoped credentials and talk exclusively to the public Hub / `mm` contract — the exact same surface available to any third-party integration.
- **Capability discovery, never brand checks:** Optional or paid capabilities are advertised via `GET /v1/status` (`features`) and `Megamind-Person-Features` HTTP headers. Missing capabilities return `501 unsupported_feature`. Clients toggle UI strictly by advertised capability, never by hub domain or brand name.
- **Zero core contamination:** No extension imports, no extension database schemas, and no license checks exist inside the Apache 2.0 core.
- **Litmus test:** Turning off RSI (or any paid module) leaves Megamind sending, receiving, routing, and replying 100% normally.

---

## 2. Core Architectural Consensus

### 2.1 Single Topology: Self-Host = Managed
Self-hosted deployments (`deploy/selfhost/compose.yaml`) run the same program as Megamind Cloud: **one `megamind` container and Caddy** (about 100 MB of memory, SQLite, automatic HTTPS).
- Zero topology drift between self-hosted and managed instances.
- Self-hosters do not need to build or sign `mm` binaries: `mm` comes signed from the project's GitHub releases, or from the files they put in their server's folder, and `/login` shows the commands with its own address. A fork releases its own (`docs/mm-releases.md`).

### 2.2 Single Local Interoperability Boundary: `mm`
`mm` is the sole local boundary between machines and Hubs:
- Local MCP server, loopback HTTP API (`/v1/companies/{slug}/...`), Amendment 10 live session deliveries, and Skills MCP discovery.
- **Agent** is the recommended AI harness, never a hard dependency.
- **Acceptance criterion:** A minimal non-Agent adapter can receive, reply, and resume after crash without duplicating side effects using only the public specification in `contract/`.

### 2.3 Several servers in `mm`
One person can belong to multiple organizations across different operators (e.g., our cloud and a self-hosted company or university server).
- `mm` tracks companies by immutable ID and `base_url`, preserving `remote_slug` for upstream API paths while guaranteeing a **globally unique local `slug`** so UI state (`localStorage`, `inbox_open`, Space views) never collides across sites.
- Secrets remain strictly in the OS keychain vault; `state.json` stores only non-secret routing metadata.

---

## 3. Authorship, Trademarks & Governance

Megamind was created and architected by **Gabriel Mendonça** (see [`NOTICE`](NOTICE), which must be retained in all redistributions and derivative works per Section 4(d) of the Apache License 2.0).

The Apache 2.0 license grants broad copyright and patent rights to use, modify, and self-host the core software. It does **not** grant trademark rights to the **Megamind** name or brand (see Section 6 of `LICENSE`). Forks and independent hosted services must not present themselves as the official Megamind service.
