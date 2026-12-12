# Commercial Extension Modules Contract

Megamind follows a strict **Open-Core** architecture (see [`docs/open-core.md`](open-core.md)).

The entire multiplayer collaboration core in this repository is licensed under **Apache 2.0**. Commercial products — managed hosting for companies, schools, and universities, priority updates, and paid extension modules starting with **RSI** — live strictly **outside this repository and out-of-process**.

This document defines the public contract that allows any paid module (RSI and future modules) to integrate cleanly with Megamind without forking the core or introducing proprietary imports.

---

## 1. Non-Negotiable Boundary Rules

1. **Out-of-repo & out-of-process:** Commercial modules run as separate services/processes. The Apache 2.0 core never imports proprietary packages or carries license checks inside open-source features.
2. **Public APIs only:** Modules interact with the Hub (`server/`), Control Plane (`control/`), and `mm` (`node/`) exclusively through documented HTTP/SSE/MCP contracts.
3. **Graceful degradation (`501 unsupported_feature`):** Any client requesting a capability not enabled on a given Hub or `mm` daemon receives a structured `501` error (`{"error":{"code":"unsupported_feature","message":"..."}}`), never an opaque crash or hidden paywall inside a core route.
4. **Security invariants preserved:** Commercial modules never bypass:
   - OS-vault credential storage in `mm`;
   - Hub-enforced tenant/device/Space Pass scoping (`mm_pass_` cannot access MCP, SSH, or company-wide routes);
   - Server-side secret scanning (`omniV7Scan`) on writes;
   - Inbox-only prompt-injection defense (`from_role: "guest"` never auto-spawns local agents).

---

## 2. Capability Discovery

Clients (Desktop App, CLI, AI harnesses) discover enabled commercial or optional modules exclusively through capability negotiation:

| Layer | Mechanism | Example |
| --- | --- | --- |
| Local daemon (`mm`) | `GET /v1/status` → `features[]` | `"space_pass_v1"`, `"person_requests_v1"`, `"mod_rsi_v1"` |
| Company Hub (`/person/*`) | Response header `Megamind-Person-Features` | `group_post,people_presence,space_pass` |
| Company Hub (MCP) | `initialize.capabilities.<tenant>` | Advertised feature map |

Rules for module feature flags:
- Use an explicit, versioned module namespace: `mod_<module>_v<N>` (for example, `mod_rsi_v1` for the first RSI commercial module).
- Never overload or mutate existing core feature flags (`chat_person_v1`, `spaces_v1`, `space_pass_v1`, `person_requests_v1`, `sessions_v1`).

---

## 3. Reverse-Proxy / Sidecar Composition Pattern

On a managed or self-hosted deployment that licenses a commercial module (e.g., RSI):

1. **Ingress routing (Caddy / reverse proxy):** Routes `/api/<slug>/ext/<module>/*` (or a dedicated module subdomain) to the out-of-process commercial module container.
2. **Identity & scope verification:** The module validates user/device tokens against the Control Plane OIDC JWKS (`/.well-known/jwks.json`) and/or Hub introspection — never reading the Hub's internal SQLite database directly.
3. **Event consumption:** The module subscribes to public SSE streams or webhooks using least-privilege service tokens, and posts results back through standard Hub APIs with explicit provenance.
4. **Uninstalled behavior:** When a module is not deployed, clients omit its UI panels based on capability discovery, and direct calls return `501 unsupported_feature`.

---

## 4. Commercial Offerings Built on This Contract

- **Managed Megamind Cloud (`megamind.ogtecnologia.com.br`):** Turnkey deployment, monitoring, backups, and maintenance for **companies, schools, and universities**.
- **Priority Updates:** Dedicated rollout channel and SLA-backed upgrades across Hub, Control Plane, and Desktop/CLI clients.
- **RSI (first commercial module):** Separate paid module plugging into Megamind through this contract; additional commercial modules follow the exact same `mod_<name>_v<N>` capability interface.
