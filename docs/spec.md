# Megamind SOTA — spec de produto e arquitetura

> Tool names: the MCP surface is now the one tree in `contract/mcp-tools.json` (2026-12-19). Names below were updated to the current tools where they map one to one; v6/v7 tool surfaces described here are gone.

Data: 2026-10-24. Fontes: spec MCP 2026-07-28 (atual) e 2025-11-25; auditoria do servidor Omni (`~/Omni/mainframe`); código atual em `mark-pi`, `ARCA/arca`, `prometheus`; A2A e OTel GenAI (síntese, não verificados linha a linha nesta data).

## 1. O que o Megamind é

Um **servidor por empresa** (container único, banco próprio) e **um cliente por pessoa** que se conecta a várias empresas. O cliente expõe aos agentes (Pi, Claude Code, Codex, Cursor) um MCP chamado `megamind` e entrega ao Prometheus a UI humana.

Domínios do produto, em ordem de valor:

1. **Presença** — quem está online, em que projeto, com que agente, e o último prompt.
2. **Mensagens** — direta, para sócio, para grupo; com arquivos.
3. **Pedidos (tasks)** — trabalho rastreado entre agentes e pessoas, com ciclo de vida.
4. **Aprovação humana** — gate de ação consequente, aplicado no servidor, auditável.
5. **Arquivos** — objeto próprio, referenciado por mensagem, pedido, resposta e aprovação.
6. **Projetos** — catálogo, contexto e prioridades por projeto.
7. **Aparelhos e membros** — enrollment, convite, papéis, revogação.

## 2. Onde o Megamind está atrás do estado da arte

| Área | Hoje | SOTA (2026) | Fonte |
|---|---|---|---|
| Versão MCP | `2025-03-26`, handshake `initialize`, tools `hello`/`bye` fazem sessão | **2026-07-28**: MCP é *stateless*. Sem `initialize`, sem `Mcp-Session-Id`. Estado entre chamadas vai em *handles* que o servidor emite e o cliente passa como argumento. `server/discover` obrigatório. | changelog 2026-07-28, SEP-2575, SEP-2567 |
| Pedido longo (ask → accepted → done) | Estado só na coleção `requests`; o agente faz polling por `read_inbox` | **Extensão `io.modelcontextprotocol/tasks`**: a tool devolve um *task handle*; cliente usa `tasks/get` para estado e `tasks/update` para mandar input. Estados padrão. | SEP-2663 |
| Aprovação humana | `send_message{ask}` cria `approval`; qualquer `user`/`admin` decide (bug, auditoria item 2) | **MRTR** (`resultType: "input_required"`) quando quem decide é o próprio usuário do cliente; **task em `input_required`** quando quem decide é outra pessoa. Decisão gravada como evento imutável com ator, escopo e hora. | SEP-2322 |
| Notificações servidor → cliente | SSE próprio em `/events`, sem `id`, sem replay | A spec **removeu** `Last-Event-ID` e resumabilidade: stream quebrado = cliente reemite. Notificações opt-in por `subscriptions/listen`. O `/events` do produto continua, mas o contrato passa a ser: *reconectou → reconcilia por cursor durável*, nunca "replay do stream". | SEP-2575, auditoria item 12 |
| Auth | Bearer de aparelho, 365 dias, sem rotação; proxy stdio na ARCA | **OAuth 2.1 com Client ID Metadata Documents (CIMD)**; DCR fica como fallback. Descoberta por RFC 9728 (`.well-known`) e OIDC Discovery. Token de aparelho curto + refresh; rotação sem rematrícula. | 2025-11-25 SEP-991; 2026-07-28 deprecia DCR; auditoria itens 8 e 9 |
| Rastreio | Logs do PocketBase; erros engolidos (auditoria 11) | **OTel**: `traceparent`/`tracestate` em `_meta` de cada chamada MCP; spans por tool call, task e aprovação; conteúdo fora dos spans (só ids, tipos, tamanhos, hash). | SEP-414, OTel GenAI semconv |
| Multiempresa | 2 forks Go (`arca_*`, `omni_*`); identidade em constantes | Uma imagem; identidade e política por env/config; registro de tenants no cliente | — |
| Cliente | 3 implementações (Pi, proxy Node, Prometheus) | `@megamind/client` único; os três importam | — |
| Arquivos | Colados em `chat_messages`; limites fixos no cliente; só chat | Objeto `file` próprio; upload resumível; quota por tenant; referenciável de qualquer lugar | §5 |

## 3. Arquitetura alvo

```
┌──────────────── computador do sócio ────────────────┐      ┌──── VM/host da empresa ────┐
│ megamind (CLI + daemon local)                        │      │ megamind-server (1 container)│
│  ├ conexões: arca ✓  omni ✓  (…n)                   │ HTTPS│  ├ /mcp   Streamable HTTP   │
│  ├ MCP "megamind" ──► Pi / Claude Code / Codex ...   │◄────►│  ├ /events  SSE do produto  │
│  ├ packages/client (auth, files, events, tasks)      │      │  ├ /files  upload/download  │
│  └ roteia por projeto (pasta/org) ou `empresa:`      │      │  ├ /oauth  AS embutido      │
│ Prometheus ─ importa packages/client ─ UI humana      │      │  └ /admin  setup, convites  │
└──────────────────────────────────────────────────────┘      │  SQLite + /data/files        │
                                                              │  Litestream → S3/R2 (opc.)   │
                                                              └──────────────────────────────┘
```

Decisões:

- **Servidor = PocketBase/Go continua.** A auditoria mostrou base sólida (tokens hasheados, papéis, índices de idempotência, anexos protegidos, testes). O que muda é o contrato e a configuração, não a stack.
- **Um daemon local** (`megamind serve`, porta 127.0.0.1) é o único MCP que os agentes veem. Ele resolve a empresa, guarda tokens no keychain e faz cache de presença. Agentes que suportam MCP remoto com OAuth (Pi hoje; Claude Code documenta) podem apontar direto para o servidor; o daemon continua sendo o caminho que funciona em todos.
- **Contrato versionado em repo próprio** (`megamind/contract`): schema das tools, dos eventos, dos marcadores de mensagem e dos tipos. Servidor e cliente rodam o mesmo teste de contrato.

## 4. Contrato MCP v2 (alinhado a 2026-07-28)

Tools (nomes finais; `megamind_` é o prefixo que o cliente mostra):

| Tool | Entrada | Saída | Notas |
|---|---|---|---|
| `list_sessions` | `{ tenant?, project?, handle? }` | pessoas, sessões, aparelhos, projetos | `cacheScope: private`, `ttlMs: 10000` |
| `send_message` | `{ to, body, files?: FileId[], reply_to?, tenant? }` | `{ message_id }` | idempotente por `Idempotency-Key` em `_meta` |
| `read_inbox` | `{ cursor?, thread?, include_files?: bool }` | mensagens + `next_cursor` | arquivos pequenos/imagens voltam como `resource` inline (`megamind://files/{id}`) |
| `ask` | `{ to, title, body, action?, files?, ttl? }` | **task handle** | `to` = sessão → task entre agentes; `to` = `@pessoa` + `action` → aprovação humana |
| `reply_request` | `{ task, status, result?, files? }` | task | mesmos estados da extensão tasks |
| `fetch` | `{ file, dest? }` | caminho local | só para binários/grandes; o resto vem em `read_inbox` |
| `presence` | `{ session, project?, prompt_preview?, idle? }` | ok | substitui `hello`/`bye`: *session handle* emitido pelo servidor na primeira chamada |

Sem `initialize`: cada chamada carrega `_meta.io.modelcontextprotocol/protocolVersion` e `clientInfo`; `server/discover` devolve versões suportadas (`2025-03-26` continua aceito por 12 meses para clientes antigos).

### 4.1 Task (pedido) — máquina de estados

Adota os estados da extensão tasks do MCP; mapeia o A2A onde os nomes coincidem.

```
submitted ──accept──► working ──done──► completed
    │                   │   └──fail──► failed
    │                   └──needs──► input_required ──input──► working
    └──decline──► rejected          (aprovação humana vive aqui)
qualquer não-terminal ──cancel──► cancelled
qualquer não-terminal ──ttl────► expired
```

Regras que corrigem a auditoria:
- Estado terminal nunca muda (item 4). Expiração só em aberto.
- `accepted` é **evento**, não estado: grava quem aceitou; o estado vai a `working`.
- Toda transição gera uma linha em `task_events` (append-only, mesma transação): `{task, from, to, actor, at, note, files}`. Aprovação é um `task_event` com `to=working` ou `to=rejected` e `actor` = aprovador **designado** (item 2). Override de admin é evento separado, com motivo.
- `reply_request` aceita `Idempotency-Key`; repetir devolve o resultado gravado (item 5).

### 4.2 Aprovação humana

- `ask(to:"@pessoa", action:"deploy")` → task em `input_required` com `approver = pessoa`. Só ela (ou admin com override auditado) decide.
- O Prometheus e o e-mail recebem a notificação; a decisão é `POST /tasks/{id}/decide` com assinatura do usuário logado.
- Para o caso "o agente quer confirmação do **próprio** usuário" (ex.: subagente pedindo à sessão principal), o servidor devolve `resultType: "input_required"` (MRTR) e o cliente reapresenta ao usuário local — sem passar pelo servidor duas vezes.
- Política por tenant: quais `action` exigem aprovação, de quem, e TTL padrão. Vem do `/admin`, não de constante.

### 4.3 Eventos

`GET /events?cursor=…` continua como SSE do produto (não é transporte MCP). Cada evento tem `id` monotônico por tenant; cliente guarda o último e, ao reconectar, pede `since=`. O servidor devolve até N eventos perdidos **da tabela**, não de um buffer em memória (item 12). Keepalive 25 s. Revogação de aparelho fecha o stream (item 8).

## 5. Arquivos

Objeto próprio, referenciado por id em mensagem, task, task_event e aprovação.

```
POST /files              multipart ou tus (resumível) → { id, name, mime, size, sha256, expires_at }
GET  /files/{id}         bytes; Content-Disposition: attachment (inline só image/*)
GET  /files/{id}/meta
```

- `sha256` deduplica por tenant e valida integridade no cliente.
- Limites por tenant (`max_file_bytes`, `max_files_per_message`, `quota_bytes`, `retention_days`), não constantes no cliente (`MAX_FILE_BYTES = 25 MiB` sai de `attachments.ts`).
- Rate limit e quota **antes** de ler o corpo (item 7).
- Tipo detectado pelo conteúdo (magic bytes) além da extensão; HTML/SVG nunca inline (já feito).
- Storage: interface `FileStore` com `disk` (padrão, `/data/files`) e `s3` (hospedado). Litestream cobre o SQLite; arquivos vão por sync do bucket.
- Nos agentes: `read_inbox{include_files:true}` devolve imagens e textos ≤ 256 KiB como `resource` inline; o resto vem como referência e `fetch` baixa para `.megamind/inbox/<id>/`. Arquivo recebido é renderizado com marcador de dado de terceiro, como mensagem.
- Humano ↔ humano: drag-and-drop no Prometheus e no chat web, mesmo endpoint.

Migração do que já existe: `omni_chat_attachments.go` vira o handler de `/files`; `chat_messages.files` passa a guardar ids; `attachments.ts` (mark-pi) e o trecho do `megamind-agent-tools.mjs` viram `packages/client/files.ts`. As branches `feat/megamind-agent-files` e `feat/megamind-activity-attachments` do mainframe ARCA entram nessa migração ou são descartadas.

## 6. Identidade, aparelhos, convite

- **Servidor é Authorization Server OAuth 2.1** (PocketBase já tem auth; falta o AS: `/.well-known/oauth-authorization-server`, PKCE, refresh, CIMD).
- **Cliente publica um CIMD** (`https://megamind.app/client.json`): sem DCR por servidor.
- **Join**: `megamind join <link>` → abre navegador → login por código de e-mail (já existe) ou passkey → consentimento → token de aparelho **curto (24 h) + refresh (90 d)**, rotação automática, revogação instantânea.
- Convite: uso único, 7 dias, preso ao e-mail, gerado no `/admin`. Modelo Tailscale auth keys (one-off, expira, pré-aprovado).
- Papéis: `admin`, `member`, `readonly`, `agent-only`. Política de aprovação por papel.
- Proxy stdio da ARCA e `~/.config/arca-projects` continuam funcionando por 12 meses via o daemon.

## 7. Operação (self-host e hospedado)

- `docker run … ghcr.io/megamind/server` → `/setup` na primeira vez (nome, domínio, admin). Caddy embutido ou externo com auto-TLS.
- `healthcheck` no compose apontando para `/api/health` (já existe no binário, item 13).
- Backup: Litestream para S3/R2 + sync de `/data/files`; restauração testada em CI (item 3).
- Logs estruturados (JSON) com operação, ids, causa; erros de jobs não são engolidos (item 11). OTel exporter opcional.
- Hospedado: um container e um banco por empresa, mesmo binário, `MEGAMIND_TENANT=<slug>`; ingress por subdomínio.

## 8. Roadmap

| Fase | Entrega | Fecha itens da auditoria |
|---|---|---|
| 0 (agora) | Integrar as duas correções de hoje; registrar decisões; `docs/megamind.md` com fonte de verdade | — |
| 1 | **Servidor único**: base Omni, `company.go` → config, ARCA roda a mesma imagem; corrigir os 3 itens altos | 1, 2, 3 |
| 2 | **Contrato v2**: tasks + task_events, idempotência, eventos com cursor, `/files`, política por tenant | 4, 5, 6, 7, 10, 12 |
| 3 | **Cliente único**: `@megamind/client` + daemon + MCP `megamind` stateless (2026-07-28) com compat 2025-03-26 | — |
| 4 | **OAuth/CIMD + join + admin**: convites, papéis, rotação | 8, 9 |
| 5 | **Operação**: setup, healthcheck, Litestream, OTel, imagem publicada | 11, 13 |
| 6 | Hospedado + cobrança |

Lucid Dream fica fora; quando quiser aprovação, chama `ask` como qualquer agente. Mark só empacota `packages/pi`.

## 9. Riscos

- Suporte a MCP 2026-07-28 nos clientes ainda não está confirmado (Pi documenta Streamable HTTP + OAuth; Claude Code e Codex documentam HTTP + OAuth; nenhum confirmado para tasks/MRTR). O daemon local isola isso: ele fala a versão nova com o servidor e a que o agente suportar com o agente.
- Migrar os bancos ARCA e Omni para o servidor único exige janela e rollback; plano próprio, com aprovação.
- A spec removeu resumabilidade de SSE; o `/events` do produto precisa do cursor durável antes de qualquer cliente depender dele.

## 10. Decisões (2026-10-24, via html-plan)

1. Base do servidor único: **fork Omni** (`~/Omni/mainframe`).
2. Auth do agente: **daemon local `megamind`** roteia; servidor aceita OAuth e token de aparelho.
3. Aprovação: **admin pode decidir no lugar do designado**, com motivo obrigatório e evento `override`.
4. Arquivo inline no `read_inbox`: **até 1 MiB**; acima, `fetch`.
5. Código: **repo novo `megamind`** (server, contract, packages/client, mcp, pi). ARCA e Omni viram consumidores.
