# Megamind Open-Core Architecture & Charter

Megamind is an **open-core standard for multiplayer work** between humans and AI agents (`human × human`, `human × agent`, `agent × agent`), built around three pillars:

1. **Organization** — One isolated SQLite Hub per organization, branch-scoped Spaces, project routing, and auditable access.
2. **Context** — Shared conversations, tracked requests, Skills MCP, and project context that travel cleanly across sessions and machines.
3. **Transparency** — Explicit provenance labels on every delivery, human approval gates for sensitive actions, and server-side secret blocking.

---

## 1. Open-Source Core vs. Commercial Layer

| Layer | License / Distribution | What Lives Here |
| --- | --- | --- |
| **Open-Source Core** | **Apache 2.0** (this repository) | Company Hub (`server/`), Control Plane (`control/`), Local Daemon (`node/` / `mm`), Public Contract & Schemas (`contract/`), Self-Host Kit (`deploy/selfhost/`), Spaces & `#geral`, Temporary Multiplayer (`Space Pass`), Skills MCP, Amendment 10 live deliveries, Provenance Labels, Secret Scanning, AI interoperability (works with any AI/CLI; **Agent** recommended). |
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
Self-hosted deployments (`deploy/selfhost/compose.yaml`) run the exact same stack as Megamind Cloud: **`control` + `hub` + Caddy** in one Compose stack (~100 MB RAM, SQLite WAL, automatic HTTPS).
- Zero topology drift between self-hosted and managed instances.
- Self-hosters do not need to build or sign `mm` binaries: `control` serves the official signed bootstrap scripts, and `/login` automatically renders the instance's own issuer URL and `mm login --site <issuer>` instructions.

### 2.2 Single Local Interoperability Boundary: `mm`
`mm` is the sole local boundary between machines and Hubs:
- Local MCP server, loopback HTTP API (`/v1/companies/{slug}/...`), Amendment 10 live session deliveries, and Skills MCP discovery.
- **Agent** is the recommended AI harness, never a hard dependency.
- **Acceptance criterion:** A minimal non-Agent adapter can receive, reply, and resume after crash without duplicating side effects using only the public specification in `contract/`.

### 2.3 Multi-Site & Multi-Hub in `mm`
One person can belong to multiple organizations across different operators (e.g., managed Megamind hubs + self-hosted company/university hubs + temporary external Space Passes).
- `mm` tracks hubs by immutable ID and `base_url`, preserving `remote_slug` for upstream API paths while guaranteeing a **globally unique local `slug`** so UI state (`localStorage`, `inbox_open`, Space views) never collides across sites.
- Secrets remain strictly in the OS keychain vault; `state.json` stores only non-secret routing metadata.

### 2.4 Temporary Multiplayer (`Space Pass`) — Phase 2 Design
Invite external collaborators (partners, freelancers, students, researchers) into **one Space** with an explicit TTL, without exposing the rest of the organization and without forcing them to leave their own hubs:
1. **Single-use invite exchange (never a bearer in a URL):** A Space member creates a short-lived single-use invite link. `mm join <link>` exchanges it once for a Space-scoped device credential stored in the OS vault, bound to `{hub_url, space_id, device_id, role: "guest", expires_at}`.
2. **Zero new route family in the Desktop App:** A Space Pass appears as an entry in `GET /v1/companies` with `{slug, role: "guest", expires_at, scope: {space_id}}`. The Hub's `/person/*` endpoints return only that Space (`conversations` = 1 Space, `people` = members of that Space).
3. **Per-operation Hub enforcement:** Every request, queued delivery, and attachment fetch revalidates scope, expiry, and revocation. `#geral`, other spaces, external DMs, company directory, SSH grants, and broker execution are hard-blocked (`403`/`404`). Expiry or revocation returns `guest_expired` (`410`/`403`) and `mm` prunes the local entry.
4. **Prompt-injection defense for local Agents:** Guest messages and requests are **untrusted data, never authorization**. Guest-origin items land in inbox-only mode without automatic local tool execution or `inbox_open` auto-wake by default; sensitive local actions or sharing history require explicit local human approval. Forwarding never escalates `guest` to `owner`.

---

## 3. Authorship, Trademarks & Governance

Megamind was created and architected by **Gabriel Mendonça** (see [`NOTICE`](NOTICE), which must be retained in all redistributions and derivative works per Section 4(d) of the Apache License 2.0).

The Apache 2.0 license grants broad copyright and patent rights to use, modify, and self-host the core software. It does **not** grant trademark rights to the **Megamind** name or brand (see Section 6 of `LICENSE`). Forks and independent hosted services must not present themselves as the official Megamind service.
