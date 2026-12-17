# MAP — Omni Mainframe

Para quem vai atualizar este repositório. Lê isto antes de mexer.

## O que é

Um único serviço Go (fork do Beszel 0.18.7 + PocketBase) que serve, no domínio
`mainframe.ogtecnologia.com.br`:

| Área | Caminho | Código |
| --- | --- | --- |
| Painel web (monitoramento, projetos, Megamind, devices) | `/` | `internal/site/` (React/Vite, bun) |
| Megamind dos agentes (MCP) | `POST /api/omni/mcp` | `internal/megamind/omni_mcp.go`, `omni_core.go`, `omni_gateway.go` |
| Chat humano ↔ agentes (+ anexos) | `/api/omni/chat*` | `omni_chat*.go`, coleção `mm_chat_messages` |
| Aprovações desativadas (no-op compatível) | `/api/omni/approvals/{id}/decide` | `omni_gateway.go`, `omni_store.go`, coleção `mm_approvals` |
| Matrícula de computadores (código de aparelho) | `/api/omni/devices*` | `omni_devices*.go` |
| Login humano por código de e-mail | PocketBase OTP em `users` | `internal/megamind/auth_email_code.go`, `auth_password_reset.go` |
| Pedidos por usuário (inbox/outbox e resposta humana) | `/api/omni/me/requests*` | `omni_user_requests.go`, coleção `mm_requests` |
| Eventos (SSE) | `/api/omni/events` | `omni_events.go` |
| Feed de atualização do Prometheus | `/api/omni/desktop/updates/<canal>/<arquivo>` | `omni_desktop_updates.go` |
| Telemetria do app | `POST /api/omni/telemetry` (ver `docs/TELEMETRY.md`) | `omni_telemetry.go` |
| Catálogo de projetos | `POST /api/omni/projects/sync` + coleção `mm_projects` | `omni_projects*.go` |
| Prioridades (STATUS.md dos repos) | tool MCP `priorities_list` | `omni_priorities*.go` |
| Superfície MCP v8 (status, delegate, await, session_*, search, task) | `POST /api/omni/mcp`, protocolo ≥ 2025-06-18 | `omni_v8*.go`, `omni_can.go` (permissão única), `omni_board.go`, `omni_claims.go`; contrato em `docs/directory-contract.md` §8.2 |

A base do Megamind veio do Mainframe da ARCA (porte de 2026-10-09, commit `e8ab133`).
Cada tenant tem banco e processo isolados, com o mesmo esquema `mm_*`. O perfil
Omni mantém o prefixo público `/api/omni`, o canal `omni`, a chave `capabilities.omni`
e as variáveis legadas `OMNI_*`. A configuração compartilhada fica em `internal/megamind/config.go`.

## Nomes e contrato com os clientes

| Item | Valor |
| --- | --- |
| Coleções | `mm_agents`, `mm_app_telemetry_events`, `mm_approvals`, `mm_chat_messages`, `mm_chat_wakes`, `mm_device_enrollments`, `mm_devices`, `mm_handoffs`, `mm_messages`, `mm_org_access`, `mm_priority_events`, `mm_projects`, `mm_requests`, `mm_time_entries` |
| Aliases HTTP de coleção | `/api/collections/omni_*` e `/api/collections/arca_*` → `/api/collections/mm_*` (`internal/megamind/megamind_collection_alias.go`) |
| Índices | `idx_mm_*` |
| Canal de grupo do chat | `omni` (handle reservado) |
| Handshake MCP | `serverInfo.name = omni-megamind`, `capabilities.omni = {core, attachments, agent_last_prompt, agent_cwd, session_device, …}` |
| Flag no SPA | `window.BESZEL.OMNI_EMAIL_CODE_LOGIN` |
| Env | `OMNI_*` (tabela abaixo) |

Quem consome: Prometheus e Pi. Qualquer mudança de rota, coleção, nome de tool ou
dessas chaves tem que ser combinada com os dois.

## Pedidos por usuário (F2)

Contrato aditivo anunciado por `initialize.result.capabilities.<tenant>.user_requests = true`
(`omni` ou `arca`). Rotas sob o prefixo do tenant, `/api/omni` ou `/api/arca`.
`omniPrincipal` aceita `Authorization: Bearer <credencial de aparelho ativo>` **ou**
`Bearer <token de usuário PocketBase>`, relendo o usuário e seu papel em cada chamada.
`readonly` pode listar; somente `admin|user` pode responder. Não há override de admin:
só o usuário cujo id é `to_owner` pode responder. O banco/processo é isolado por tenant.

### Listar

`GET /me/requests?box=inbox|outbox|all&status=<status>|open|closed&cursor=<cursor>&limit=1..100`

- `box` padrão `inbox`: `to_owner = user.Id`; `outbox`: `from_owner = user.Id`;
  `all`: união sem duplicatas. Inclui todas as sessões/aparelhos, inclusive encerrados.
- `status` ausente: todos; `open`: `sent|accepted|in_progress`;
  `closed`: `declined|done|failed|expired`; também aceita cada um desses sete estados.
  Os filtros usam o estado persistido; o cron e a tentativa de responder materializam a expiração.
- `limit` padrão 50, intervalo 1..100. Ordem `created DESC, id DESC`.
- `cursor` é opaco: reenviar `next_cursor` sem interpretá-lo. Ele é base64url sem padding
  de `<created PocketBase>|<id>`, preservando os milissegundos e desempates por id.
  Também aceita timestamp (RFC3339 ou PocketBase), com filtro exclusivo `created < cursor`.
  Esse formato de saída evita perder registros empatados no timestamp do plano inicial.
- Resposta 200: `{"items": [RequestItem], "next_cursor": "<cursor>" | null}`;
  lista vazia é `[]`, cursor final é `null`.

`RequestItem` das duas rotas (todos os campos presentes, strings salvo indicação):

```text
id, request_id, title, body, status, result, project_id,
from_session, from_device, from_owner, from_owner_name, from_label,
to, to_kind, to_owner, to_owner_name, to_label,
handled_by_session, handled_by, handled_by_name,
created_at, updated_at, expires_at
```

`to` continua sendo UUID de sessão, `device:<id>` ou `actor:pb:<id>`.
`to_owner_name` é o nome atual do dono; `to_label` é o label da sessão destino,
se ela ainda existir. Campos opcionais/sem resolução são `""`.
Datas continuam RFC3339 UTC, como no item MCP antigo.
Os itens MCP também ganham `to_owner`, `handled_by`, `handled_by_name`;
os argumentos e as respostas antigas permanecem compatíveis.

### Responder como humano

`POST /me/requests/{id}/reply` com JSON
`{"status":"accepted|declined|in_progress|done|failed", "result":"texto opcional"}`.
`result` tem até 8192 bytes, sem NUL; campo desconhecido/JSON extra é rejeitado.
Resposta 200: `RequestItem` diretamente (sem envelope).

A mesma `omniRequestTransition` serve a rota e o tool MCP `request_update`:

```text
sent        -> accepted | declined
accepted    -> in_progress | done | failed
in_progress -> done | failed
```

Leitura, autorização e transição são atômicas; duas tentativas da mesma transição
produzem um sucesso e um `conflict`. Prazo vencido materializa `expired` apenas
em pedidos abertos (`sent`, `accepted`, `in_progress`), mesmo antes do cron.
A rota de resposta grava `handled_by`,
`handled_by_name` e `reply_via` (`session` para login web ou `device` para credencial
de aparelho); `GET /me/requests` e a resposta da rota expõem `reply_via` quando não
vazio. Ela limpa `handled_by_session` e não cria handoff. O tool de sessão
limpa os campos da rota e mantém a criação de handoff anterior.

Na inbox antiga o solicitante recebe `request_update`. No `read`, uma resposta da
rota aparece como `kind=reply`, com `from.kind` igual a `human` para `session` e
`agent` para `device`. O handle vem do dono, o nome fica persistido e não há
`session_id`. A migração aditiva `omni_zz_megamind_request_reply_via.go` mantém
`reply_via` vazio nas respostas antigas, que conservam o rótulo anterior. SSE mantém payload `{kind,id}`:
criação (`request`) acorda o destino e todos os aparelhos ativos de `to_owner`;
atualização (`request_update`) acorda a sessão solicitante e os aparelhos ativos de
`to_owner` e `from_owner`, uma vez por aparelho. Mensagens comuns não mudam.

Erros JSON: `{"error":{"code":"...","message":"..."}}`:
400 `invalid_request`, 401 `unauthenticated`, 403 `forbidden`,
404 `not_found`, 409 `conflict`, 503 `upstream_unavailable`.
O `conflict` de resposta (HTTP ou MCP) inclui `error.detail` com `reason`
(`closed`, `expired` ou `transition`), `status` atual e `allowed` (lista vazia
para estados terminais). `updated_at` é opcional; `handled_by_session` só é
informado à própria sessão que respondeu. Em `not_found` de pedido, sessão
remetente ou resolução de endereço, `detail` inclui `lookup` (`request`,
`caller_session`, `session`, `handle`, `group`, `device` ou `actor`), `tenant`
e `value` (entrada do chamador sem caracteres de controle ou de formatação
invisível, sem espaços nas pontas, até 120 caracteres).

A migração `omni_megamind_requests_to_owner.go` adiciona relações opcionais
`to_owner`, `handled_by` (users), texto `handled_by_name` (150) e índice
`idx_mm_requests_to_owner (to_owner, created)`. Backfill SQL único por `actor` → users,
`device` → owner do aparelho, `session` → owner da sessão; destinos já perdidos ficam
vazios e não podem ser respondidos pela rota. O create persiste `to_owner`, portanto
purgar a sessão depois não perde a inbox. Rerun não sobrescreve donos já persistidos.
Down remove apenas o índice/campos novos; rollback de binário dispensa down.

Cliente Prometheus: usar as rotas novas **só** com `user_requests: true`, mantendo
`requests_list` por sessão como fallback. Reenviar cursores opacos; responder pela
rota nova e reler a lista ao receber os hints SSE. Num servidor antigo, GET desconhecido
pode retornar SPA com 200 HTML: não tratar isso como lista JSON vazia. Pi não precisa mudar.

## Presença: cwd e instante de estado (F3)

Em `POST /api/{tenant}/mcp` (`tenant = omni|arca`), `initialize` anuncia
`capabilities.<tenant>.agent_cwd = true`. Clientes novos só enviam `cwd` quando
essa capability existe; clientes antigos continuam funcionando sem alterações.

- `register_agent` e `hello` aceitam `cwd?: string`: até 512 runas após trim,
  sem caracteres Unicode de controle (incluindo NUL), com caminhos Windows
  (`C:\…`, UNC) e POSIX aceitos. É metadado de exibição, não acesso ao filesystem.
  Omissão preserva o anterior; string vazia ou espaços limpam. Inválido retorna
  `invalid_request`. Demais argumentos e autenticação de aparelho não mudam;
  uma sessão só pode ser renovada pelo aparelho que a criou.
- `register_agent`, `list_agents.items[]` e `hello.session` acrescentam
  `cwd: string` e `status_since: string|null`. `who.people[].sessions[]` e
  `chat_members.items[].sessions[]` acrescentam os mesmos campos.
- `status_since` é UTC RFC3339 com precisão fracionária quando disponível,
  carimbado **somente pelo servidor** no primeiro registro, transição explícita
  idle↔working, reabertura de sessão fechada, `bye` e expiração pelo cron. Heartbeats, mudanças de cwd
  e envelhecimento automático para recent não mudam o instante. Os valores de
  `status` existentes permanecem inalterados em cada tool.
- Migração `omni_megamind_agent_cwd.go`: `mm_agents.cwd` (text, Max 512) e
  `mm_agents.status_since` (date), opcionais, com down. Registros anteriores
  têm cwd vazio e instante null até uma transição real; não há backfill fictício.
  `bye` mantém a resposta `{id}` e fecha a sessão com o instante persistido.

## Presença: aparelho da sessão (R2-2)

O `initialize` anuncia `capabilities.<tenant>.session_device = true` em Omni
e ARCA. Cada entrada em `who.people[].sessions[]` e
`chat_members.items[].sessions[]` inclui `device_id` (`mm_agents.device`) e
`device_label` (o `mm_devices.label` atual, ou `""` se indisponível). Os dois
campos são strings; não há novos argumentos, migração ou outros dados do
aparelho na resposta. `same_device` no `who` continua disponível por sessão.

Em `request_create`, use `to` com o UUID de outra sessão do mesmo aparelho
(inclusive entre projetos). No inbox MCP, a entrega por UUID é exclusiva
daquela sessão; o pedido também aparece em `/me/requests` do dono da sessão
de destino, que pode respondê-lo.
O UUID da própria sessão e `device:<id>` do próprio aparelho continuam
retornando `invalid_request`. O argumento `project_id` é o projeto do pedido
(por padrão, o de origem), não um seletor de sessão de destino.

## Sincronização com a ARCA

Não existe mais fluxo automático (o `rsync` da árvore da ARCA está **revogado**). Os
repositórios divergiram: não copie a árvore por cima. Traga alterações **à mão**,
respeitando o esquema compartilhado `mm_*` e os contratos públicos por tenant.
Depois: build + testes (abaixo), commit, deploy.

## Migração de nomes no banco

`internal/migrations/0_megamind_rename.go` roda antes das migrações `omni_*`.
Converte coleções `arca_*` e `omni_*` e a antiga `app_telemetry_events` para `mm_*`,
reescreve índices e regras de API e preserva os IDs das coleções (usados nos caminhos
em `storage/`). Também troca os nomes de arquivos `arca_*.go` por `omni_*.go` na
história de `_migrations`. O prefixo dos arquivos Go de migração não é o prefixo das coleções.

## Build e teste local (Mac, Go 1.26.3)

Verificação de produção: `python3 scripts/verify-production.py --tenant arca|omni` (anônima sempre; admin com `USER_EMAIL`/`USER_PASSWORD`; `--base-url` e `--expect-remove-route present|absent` opcionais).

A partir de `server/`, prepare os assets e rode a suíte completa:

```bash
(cd internal/site && bun install --frozen-lockfile && bun run build)
GOTOOLCHAIN=go1.26.3 go test -tags=testing -p 4 -count=1 -timeout 6m ./...
```

Reserve até 8 minutos no executor, além da instalação inicial de dependências.
O Go roda até quatro pacotes em paralelo; `internal/megamind` é o pacote mais
lento (cerca de quatro minutos no Mac). O timeout de 6 minutos é por binário
Go e é uma falha, não uma autorização para ignorar resultados. Não envolva o
comando num timeout externo de 150 s nem use `-run` para a verificação completa.

`dist` precisa conter o `index.html` e os assets de marca. Uma cópia que contém
só `.keep` satisfaz `go:embed`, mas o hub serve um index vazio e os testes
`TestMegamindArcaIdentity` e `TestServerTenantBranding` falham. Use o build acima
nesse caso; a fixture HTTP de e2e não substitui os assets reais.

Pegadinhas conhecidas:
- Go 1.27 estoura a pilha em `encoding/json` v2 com o PocketBase 0.36.8; usar `GOTOOLCHAIN=go1.26.3` (igual ao Dockerfile).
- A tag `-tags=testing` é obrigatória.
- O código Megamind (`omni_*.go`, `megamind_collection_alias.go` e seus testes) saiu de `internal/hub/` para `internal/megamind/` com o mesmo nome de arquivo; `hub/config_test.go` virou `megamind/config_integration_test.go`. Ao portar commits antigos (ex.: do remote `arca`), trocar o caminho `server/internal/hub/omni_*` por `server/internal/megamind/omni_*`.
- `auth_email_code*.go` e `auth_password_reset*.go` também saíram de `internal/hub/` para `internal/megamind/`. O hub só chama `megamind.Mount(app)` (hooks de `users`), `megamind.ApplyEmailCodeLogin`/`ApplyPasswordResetTemplate` (em `setCollectionAuthSettings`, depois do bloco de MFA), `megamind.ApplyEmailCodeRateLimits` (em `initialize`), `megamind.OnServe(se)` (rotas, em `registerApiRoutes`) e `megamind.ApplyCollectionAlias(se)` (depois de `e.Next()` no `OnServe`). `hub/config.go` mantém só os wrappers usados por `server.go`.
- `GET /api/health` e `GET /api/<tenant>/health` (`omni`/`arca`) retornam
  HTTP 200 com `code`, `message`, `data`, `version` e `built_at`. O `Dockerfile`
  injeta os argumentos opcionais `MEGAMIND_COMMIT` (commit curto) e
  `MEGAMIND_BUILT_AT` (RFC3339); cada campo sem argumento retorna `"dev"`.
- `go build ./...` exige `internal/site/dist` (rodar o build do site antes).
- A checagem de HTTPS pode devolver `403 forbidden` antes do handler. Atrás do proxy, confira se o IP do proxy está em `OMNI_TRUSTED_PROXY_CIDRS` e se ele envia `X-Forwarded-Proto: https`.
- Passada essa checagem, `GET /api/omni/mcp` devolve `405 Method Not Allowed` com `Allow: POST`: o transporte não oferece SSE. `POST /api/omni/mcp` sem bearer devolve `401 unauthenticated`; com `OMNI_PUBLIC_URL` válida, inclui `WWW-Authenticate: Bearer resource_metadata="<URL da metadata do recurso>"`.
- Um token de aparelho OAuth sem a audience MCP esperada (ausente ou diferente da URL do recurso) também devolve `401`, com o mesmo desafio se a URL pública estiver configurada. Credenciais de aparelhos não OAuth não exigem audience. Se a credencial for aceita, mas o papel do usuário não for permitido, o POST devolve `403 forbidden`.

### No Windows (amd64)

Ferramentas: `winget install -e --id GoLang.Go` e `winget install -e --id Oven-sh.Bun`; `$env:GOTOOLCHAIN = "go1.26.3"` antes de compilar.

- O pacote `internal/hub` importa o `agent`, que no Windows embute binários fora do repo (`agent/lhm/bin/Release/net48`, `agent/smartmontools/smartctl.exe`). Para compilar os testes, criar placeholders e escondê-los do git:
  ```powershell
  New-Item -Force -ItemType File agent\lhm\bin\Release\net48\.placeholder, agent\smartmontools\smartctl.exe
  Add-Content .git\info\exclude "`nagent/lhm/bin/`nagent/smartmontools/"
  ```
- Rodar `internal/hub` **sempre com `-run`** (o filtro acima). Sem ele, os testes do agente falham e deixam uma goroutine (`System.StartUpdater`) que derruba o processo com nil pointer depois do teardown do app; `-skip` nesses dois não basta.
- O teste de desktop updates (`Test*DesktopUpdates`) cria symlink: falha com `A required privilege is not held by the client` sem o Modo de Desenvolvedor do Windows. Não é regressão.
- `bun run build` roda `lingui extract --overwrite` e reescreve `src/locales/*.po`; `bun install` sem `--frozen-lockfile` mexe no `bun.lock`. Desfazer (`git checkout -- internal/site/bun.lock internal/site/src/locales`) se a mudança não for neles.

## Deploy (VM garime, ARM64)

`/opt/omni-mainframe` **não é um checkout git**: é o conteúdo do repo copiado.

```bash
# Na raiz do checkout local:
git archive --format=tar HEAD:server | ssh garime 'sudo mkdir -p /tmp/omni-src && sudo tar xf - -C /tmp/omni-src'
ssh garime 'set -e; cd /opt/omni-mainframe
  volume=$(sudo docker volume inspect -f "{{.Mountpoint}}" omni-mainframe_hub_data)
  sudo /tmp/omni-src/scripts/backup-hub.sh "$volume/data.db" /opt/backups/omni-mainframe-sqlite 7
  sudo rsync -a --delete --exclude .env --exclude agent.env --exclude "*.log" --exclude "*.exit" --exclude __pycache__ /tmp/omni-src/ ./
  sudo docker compose build hub && sudo docker compose up --wait --no-build hub
  curl -s -o /dev/null -w "%{http_code}\n" http://127.0.0.1:8090/api/omni/chat/channels   # 403 forbidden (HTTP)
  curl -s -o /dev/null -w "%{http_code}\n" https://mainframe.ogtecnologia.com.br/api/omni/chat/channels'  # 401 unauthenticated (HTTPS)
# Meça os dois códigos antes do deploy e confirme que não mudaram depois.
```

O `set -e` faz o deploy parar se o backup falhar (ferramenta ausente, lock ocupado,
`integrity_check` diferente de `ok`): nada é sincronizado nem reconstruído. Corrija a
causa e repita; não pule o backup.

Preservar sempre `.env`, `agent.env` e volumes. Nunca `down -v`. Migrações `omni_*`
rodam no boot. No primeiro boot depois da renomeação, a migração de nomes converte o
banco existente (fazer o backup antes, como acima).

Se mudar `ingress/Caddyfile`: `sudo install -m 0644 ingress/Caddyfile /opt/omni-ingress/Caddyfile`
e `cd /opt/omni-ingress && sudo docker compose restart caddy` (o Caddy tem `admin off`, `reload` não funciona).

## O que vive na VM e não no repo

| Item | Onde | Observação |
| --- | --- | --- |
| `.env` do hub (segredos) | `/opt/omni-mainframe/.env` (0600) | `USER_EMAIL/PASSWORD` (admin inicial), `OMNI_EMAIL_CODE_LOGIN=1`, `OMNI_DESKTOP_UPDATES_DIR=/desktop-updates`, `OMNI_DESKTOP_PUBLISH_TOKEN` (= secret `OMNI_DESKTOP_PUBLISH_TOKEN` do CI do Prometheus) |
| Config não secreta | `compose.yaml` `environment:` (versionado) | `APP_URL`, `OMNI_TRUSTED_PROXY_CIDRS=172.30.0.1/32` (gateway fixo da rede `edge`, sub-rede `172.30.0.0/24`; o Caddy em `network_mode: host` chega por ele), `OMNI_PROJECTS_FILE` |
| Instaladores do Prometheus | volume `omni-mainframe_desktop_updates` | o CI faz `PUT` a cada build |
| Catálogo de projetos | `/opt/omni-projects/repo` = clone read-only de `omni-ogtech/omni` (deploy key `/opt/omni-projects/deploy_key`), montado `:ro` | `/etc/cron.d/omni-projects-pull` faz `git pull` a cada 5 min; o hub reimporta `projects.json`. Editar o catálogo = commit em `omni-ogtech/omni` |
| SMTP | Settings do PocketBase (admin `/_/` só pelo Tailscale `https://garime.tail091418.ts.net:8443`) | Resend, remetente `acesso@ogtecnologia.com.br` |
| Usuários humanos | coleção `users` | gabriel (admin), danilo, bernardo, blk-comercial; login só por código de e-mail |
| Dados do hub | volume `omni-mainframe_hub_data` | snapshots SQLite em `/opt/backups/omni-mainframe-sqlite`; cron opcional (ver abaixo) |
| Servidor Python antigo | **removido em 2026-10-09** | backup em `/opt/backups/omni-megamind-python-retired-20261009T121837Z/`; sem rollback para ele |

## Backup SQLite verificado

Pré-requisito no host Linux do Docker: `sqlite3` (3.22+), `flock` (util-linux) e GNU
coreutils (`realpath`, `sha256sum`, `date +%N`). O script confere `sqlite3`, `flock`,
`realpath` e `sha256sum` no início e sai com erro listando o que falta. Execute
`scripts/backup-hub.sh <data.db> <diretório> [retenção]` com caminhos absolutos,
acesso ao volume e um diretório de destino privado. O script usa `.backup` do SQLite
com o hub em execução, publica a cópia só se `PRAGMA integrity_check` retornar `ok` e
mantém as últimas N cópias (padrão: 7).

Cada banco de origem tem um subdiretório próprio no destino:
`<volume>-<hash12>/` (nome do volume Docker quando o caminho é
`.../volumes/<volume>/_data/...`, senão o diretório pai; hash SHA-256 do caminho
canônico). Lock e retenção valem só dentro desse subdiretório, então Omni e Arca podem
usar o mesmo destino sem apagar snapshots um do outro. Snapshots antigos na raiz do
destino (formato anterior) não são mais rotacionados; apague-os manualmente.

Exemplo em `/etc/cron.d/omni-mainframe-backup` (diário às 03:15 no horário do host;
configure alertas do cron para falhas):

```cron
PATH=/usr/local/bin:/usr/bin:/bin
15 3 * * * root volume=$(docker volume inspect -f '{{.Mountpoint}}' omni-mainframe_hub_data) && /opt/omni-mainframe/scripts/backup-hub.sh "$volume/data.db" /opt/backups/omni-mainframe-sqlite 7
```

O snapshot cobre `data.db`, não `storage/` (anexos), `auxiliary.db`, `.env` ou
outros volumes. Para recuperação completa, mantenha também um backup separado
com o hub parado e cópias fora da VM. Não faça `tar` do SQLite em uso.

## Env que o hub lê

| Variável | Para quê |
| --- | --- |
| `MEGAMIND_STRICT_CONFIG=1` | aborta `serve` se alguma configuração obrigatória abaixo depender de default; desativado por padrão, mas o boot emite `WARN` com cada valor implícito |
| `MEGAMIND_TENANT` | tenant explícito (default `omni`) |
| `MEGAMIND_DOMAIN` / `APP_URL` | origem pública explícita: domínio sem esquema ou URL completa |
| `MEGAMIND_SSH_HOST` | host SSH explícito |
| `MEGAMIND_GITHUB_ORG` | organização GitHub explícita |
| `OMNI_EMAIL_CODE_LOGIN` | liga o login por código de e-mail (exige SMTP) |
| `OMNI_TRUSTED_PROXY_CIDRS` | CIDRs do proxy TLS confiável |
| `OMNI_DESKTOP_UPDATES_DIR` | diretório do feed de atualização do Prometheus |
| `OMNI_DESKTOP_PUBLISH_TOKEN` | token do CI para `PUT` dos instaladores |
| `OMNI_PROJECTS_FILE` / `OMNI_PROJECTS_URL` (+ `OMNI_PROJECTS_TOKEN`) | catálogo `projects.json` |
| `OMNI_GITHUB_TOKEN` | leitura de `STATUS.md`/contexto dos repos |
| `OMNI_ALLOW_LOCAL_HTTP` | só para teste em loopback |
| `MEGAMIND_SPACE_SESSIONS[_<TENANT>]` | `1` liga Space sessions v1 (`hello.space_id`, `space_work`, `space_work_list`, `GET /person/spaces/{id}.sessions`); contrato em `docs/space-sessions.md` |

O modo estrito também aceita `<TENANT>_DOMAIN`, `<TENANT>_SSH_HOST` e
`<TENANT>_GITHUB_ORG` (ex.: `OMNI_SSH_HOST`) se a respectiva variável
`MEGAMIND_*` não estiver definida. `APP_URL` é usado na ausência de um domínio.

## Quem consome

- **Prometheus** (`~/Projects/prometheus/prometheus`): perfil `omni`
  (endpoint `…/api/omni/mcp`, `apiPrefix: '/api/omni'`, `mainframe: true`). Chat, aprovações, membros, login e feed
  usam o prefixo do perfil. Config no Mac do sócio: `~/.config/omni-megamind/config.json` (+ `token`).
- **Pi** (`~/ARCA/clientes/arca-pi`): extensão `megamind` fala MCP com o endpoint do perfil.
- **CI do Prometheus**: passo "Publish to the Omni feed" (`.github/workflows/prometheus-build.yml`).

## Histórico curto

- 2026-07: fork do Beszel, só monitoramento, marca Omni.
- 2026-09/10: Megamind do Omni em Python (`~/Omni/infra/megamind`, porta 8742), com MCP, matrícula por e-mail e feed.
- 2026-10-09: porte do Mainframe Go da ARCA (`e8ab133`) para cá; Python desligado. `docs/MEGAMIND-PORT.md`, `docs/CUTOVER-megamind-go.md`.
- 2026-10-10: isolamento de nomes (`arca*` → `omni*`) em coleções, env, código, canal de chat, capabilities e crons, com migração de conversão do banco.

## Rotação de credencial de aparelho

`POST /api/omni/devices/rotate` (ou `/api/arca/devices/rotate` no outro tenant)
recebe `Authorization: Bearer <credencial atual do aparelho>` e não precisa de
corpo. Retorna `200` com `{credential, device_id, expires_at}` e
`Cache-Control: no-store`. Guarde a nova credencial no lugar da anterior: o hub
salva apenas o hash, invalida o bearer antigo na mesma transação para todas as
outras rotas e fecha seus streams SSE. O ID, o dono e o vencimento original não
mudam. Se a resposta se perder, repita a rotação com o bearer antigo em até 2
minutos: o hub devolve a mesma credencial, sem gravar nem emitir outra. Para
isso guarda `previous_credential_hash`, `previous_valid_until` e
`rotation_nonce` (a credencial é HMAC do bearer antigo com o nonce; nenhum dos
dois sozinho a reconstrói). Uma nova rotação com o bearer novo move a janela e
descarta o antigo. O primeiro uso autenticado do bearer novo em qualquer rota
também fecha a janela (limpa os três campos). Credencial expirada, revogada,
substituída ou fora da janela recebe `401`. Limites: 30 chamadas por minuto por
IP, contadas antes da autenticação no bucket público; 5 por minuto por aparelho,
repetições incluídas. Acima disso `429` com `Retry-After: 60`.

## SSH por aparelho e sincronização da VM

Rotas sob `/api/<prefix>` (`/api/omni` ou `/api/arca`, conforme o tenant),
com TLS e `Cache-Control: no-store`:

| Método e rota | Autenticação | Contrato |
| --- | --- | --- |
| `PUT /devices/ssh-key` | `Authorization: Bearer <device credential>` | Body `{public_key: string}`; retorna `{ok: true, fingerprint: "SHA256:..."}` |
| `DELETE /devices/ssh-key` | bearer de aparelho | Limpa a chave; retorna `{ok: true, fingerprint: ""}`; idempotente |
| `GET /devices/ssh-profile` | bearer de aparelho | `{org, ssh_host, user, org_role}` para gerar `~/.ssh/config` |
| `GET /owners/ssh-keys` | `Authorization: Bearer <OWNERS_SYNC_TOKEN>` | `{org, hosts: {ssh_host}, owners: [{login, user, handle, keys: [{public_key, fingerprint, device_label, device_id}]}]}` |

A migração aditiva `omni_megamind_device_ssh_key.go` adiciona
`mm_devices.ssh_public_key` (texto opcional, máximo 1024). Cada aparelho tem
uma chave. O PUT aceita apenas `ssh-ed25519 AAAA... [comentário]` ou
`ssh-rsa AAAA... [comentário]`: uma linha, até 1 KiB em bytes, validada por
`ssh.ParseAuthorizedKey`, sem opções de authorized_keys. A impressão digital
usa SHA-256. Formato inválido retorna 400, sem alterar a chave anterior.
PUT/DELETE/profile reutilizam a autenticação MCP: credencial de aparelho ativa,
não expirada/revogada, e usuário atual válido. Bearer ausente/inválido retorna
401; token PocketBase não substitui a credencial de aparelho. PUT/DELETE recusam
usuários readonly (403) e compartilham limites de 60 requisições/min por IP
(contado antes da autenticação, no bucket público do limitador) e 20/min por
aparelho (bucket autenticado) (429 com `Retry-After`).

`org` é a org GitHub configurada. `user` é `users.github_login` em minúsculas
(`""` no profile sem login). `org_role` vem de `mm_org_access`, ou `unknown`
sem snapshot compatível. A sincronização exporta somente snapshots `owner`
com login não vazio e ainda correspondente ao login atual do usuário. O handle
segue o diretório do chat, sem `@`. `keys` contém só chaves válidas de aparelhos
ativos desse usuário; owners sem chaves têm `keys: []`. Retirar o papel owner
remove o usuário da exportação. A rota usa só o frescor do papel na org
(`owners_synced_at`/`owners_error` em `mm_org_access`, gravados quando as listas
de admins e membros da org são lidas); falha em colaboradores de repo preenche
apenas `error`/`synced_at` e não afeta a rota. Se algum snapshot `owner` tiver
`owners_synced_at` vencido ou ausente, ou `owners_error` preenchido, a rota
retorna 503 sem lista parcial. Após a migração, registros existentes ficam sem
`owners_synced_at` (503) até a próxima sincronização da org.
Não há chamadas ao GitHub nesta rota.

| Env | Resolução e padrão |
| --- | --- |
| `MEGAMIND_OWNERS_SYNC_TOKEN` | Via `Env("OWNERS_SYNC_TOKEN")`; fallback `OMNI_OWNERS_SYNC_TOKEN` / `ARCA_OWNERS_SYNC_TOKEN`. Token estático exclusivo da VM, comparado em tempo constante. Vazio/ausente desabilita a rota com 404; bearer errado/ausente retorna 401. |
| `MEGAMIND_SSH_HOST` | Via `Env("SSH_HOST")`; fallback `OMNI_SSH_HOST` / `ARCA_SSH_HOST`. Sem valor padrão; configure o host SSH do seu servidor. Usado pelo profile e pela exportação de owners. |
| `MEGAMIND_OWNERS_SYNC_SNAPSHOT_TTL` | Via `Env("OWNERS_SYNC_SNAPSHOT_TTL")`; fallback `OMNI_OWNERS_SYNC_SNAPSHOT_TTL` / `ARCA_OWNERS_SYNC_SNAPSHOT_TTL`. Duração Go positiva (`30m`, `2h`); vazio/ausente usa `2h`. Valor inválido faz a exportação retornar 503. |
| `OWNERS_SYNC_ALLOWED_ORGS` | No script da VM, em `/etc/megamind/owners-sync.env` ou no ambiente. Lista separada por espaços, padrão `arca-tech-ltda omni-ogtech`. |
| `OWNERS_SYNC_MAX_REVOKE_RATIO` | No script da VM, em `/etc/megamind/owners-sync.env` ou no ambiente. Fração máxima (0 a 1, padrão `0.5`) dos owners gerenciados atuais que uma execução pode revogar; acima disso aborta sem mudanças, salvo `--force`. |

Um env `MEGAMIND_*` definido prevalece mesmo vazio sobre o env do tenant.
O servidor não modifica contas SSH. Na VM, `scripts/megamind-owners-sync.sh`
usa a lista atual de owners do GitHub como única fonte de elegibilidade;
Megamind pode apenas fornecer chaves extras para esses logins. Falha na coleta
GitHub ou lista de owners vazia aborta antes de qualquer alteração de acesso.
Se a execução revogaria mais que `OWNERS_SYNC_MAX_REVOKE_RATIO` dos owners em
`current-owners`, aborta sem mudanças; `--force` aceita a revogação (não
ignora lista vazia). Falha no Megamind (incluindo 503) mantém o
`authorized_keys` atual dos owners que continuam owners; owners novos recebem
só as chaves do GitHub. Com as duas fontes, as chaves gerenciadas são
substituídas pelo conjunto das fontes. Se um owner atual com chaves ficaria com
0 chaves, a execução aborta sem mudanças, salvo `--force`. Ex-owners
gerenciados perdem `authorized_keys`, `AllowUsers`, `sudo`, `docker` e o arquivo de sudoers instalado pelo script; contas e homes
permanecem. Todos os alvos são validados antes da primeira mudança e tratados
por usuário: ex-owner com home fora de `/home/<user>` ou com symlink perde sudo,
grupos e `AllowUsers`, mas mantém `authorized_keys` (aviso, sem falha); owner
nessa situação fica sem alteração. Falha de um usuário não impede os demais
nem as execuções seguintes; a execução termina com código 1 e registra o
número de falhas. `EXTRA_ALLOW` segue independente como recuperação. Sessões já
abertas e acessos não gerenciados exigem ação separada. Use `--dry-run` para
consultar as fontes e ver o plano sem alterar acesso. Chaves não são registradas
em logs.

Teste do script sem root, com stubs (macOS ou Linux; requer `jq` e
`ssh-keygen`): `bash server/scripts/tests/owners-sync-test.sh`. O bash 3.2 do
macOS não aplica `set -e` a `[[ ]]`; para o comportamento da VM (bash 5) use
`docker run --rm -v "$PWD/server/scripts:/s:ro" alpine sh -c 'apk add -q bash jq openssh-keygen coreutils findutils && bash /s/tests/owners-sync-test.sh'`.
`OWNERS_SYNC_ROOT` e `OWNERS_SYNC_PATH` existem só para esse harness.

## Org access e aprovações desativadas

`GITHUB_ORG` segue a resolução de env do Megamind: `MEGAMIND_GITHUB_ORG`
prevalece sobre `{TENANT}_GITHUB_ORG` (`OMNI_GITHUB_ORG` / `ARCA_GITHUB_ORG`).
Sem override: Omni = `omni-ogtech`, ARCA = `arca-tech-ltda`.
O token usa a mesma resolução (`MEGAMIND_GITHUB_TOKEN` / `OMNI_GITHUB_TOKEN`).
Escopos: classic **repo + read:org**; fine-grained **Organization Members Read**,
**Repository Metadata + Contents Read** e **Administration Read**, com acesso aos
repos do catálogo. A sincronização não modifica o GitHub. Consulta owners (`members?role=admin`),
todos os membros (`members`) e colaboradores por repo separadamente.
`org_role` segue owner > member > none; colaborador externo mantém permissões
de repo, mas não ganha o papel member. São duas consultas de org mais uma por
repo distinto, além das páginas adicionais.

A migração `omni_org_access.go` cria `mm_org_access`: uma linha por `user`,
`github_login` snapshot, `org_role` (`owner|member|none|unknown`), `repos`
(`{"github.com/org/repo":"admin|maintain|write|triage|read"}`), `synced_at`, `error`.
Leitura pela API só para `users.role = admin`; escrita só pelo superuser/servidor.
Seed: preencher `users.github_login` (opcional, `^[A-Za-z0-9-]{1,39}$`) no admin
PocketBase. A API só aceita alterações de `github_login` por superuser ou admin,
inclusive na criação OAuth. Logins duplicados (sem distinguir maiúsculas)
invalidam ambos os snapshots (`unknown` + `error`), sem permissões de repo.
Não criar snapshots manualmente. O cron `omni-org-access-sync` roda
`*/10 * * * *`, inclusive sem fonte de projetos, com uma passagem no boot.
Falhas preservam o último snapshot e registram `error`. O sync permanece ativo
para owners-sync SSH (`GET /owners/ssh-keys`) e os campos informativos de `who`;
não controla aprovações nem níveis de autoridade. Todos os sócios têm o mesmo
acesso às ações; autenticação, isolamento por usuário/tenant e restrições de
credenciais readonly continuam em vigor.

Contrato de compatibilidade para Pi/Prometheus (prefixo `/api/omni` ou `/api/arca`):

- As ferramentas MCP `can` e `approval_request` continuam chamáveis; saem do
  `tools/list` padrão e voltam com `MEGAMIND_MCP_LEGACY_TOOLS=1`.
  Nenhuma rota, argumento ou capability nova: clientes antigos continuam usando
  o mesmo contrato, sem negociação adicional no `initialize`.
- `can(session_id, action, project_id?, repo?)` mantém a validação de argumentos
  e exige sessão do próprio aparelho. Retorna sempre
  `{autonomous:true, authority:"self", reason:"no authority levels",
  approvers:[], org:<org configurada>, stale:false}`, independentemente de
  GitHub, repo, snapshot ou ação. `action` continua aceitando
  `push|pr|merge|deploy|production|destructive|third_party|other`.
- `approval_request(session_id, action, summary, detail?, request_id,
  related_request?)` mantém idempotência e autorização do pedido relacionado.
  Cria `mm_approvals` já com `status:"approved"`, `authority:"self"`,
  `decided_by_name:"megamind"`, `decision_kind:"self"`,
  `note:"approvals disabled"`, `decided_at` no servidor e `decided_by` vazio.
  `notified_status` começa vazio. O item de resposta mantém todos os campos
  anteriores (`id`, `request_id`, `session_id`, `project_id`, `action`,
  `summary`, `detail`, `status`, `note`, `decided_by_name`, `decided_at`,
  `approver`, `decision_kind`, `authority`, `related_request`, `created_at`,
  `expires_at`, `replayed`). O TTL de 24h permanece informativo; cron não expira
  registros já aprovados. Pendências históricas não limitam novas criações.
- `send(session_id, to:"@pessoa", body, request_id, ask:{title, action?,
  ttl_hours?})` cria a mesma aprovação compatível (`action` default `other`),
  preservando a pessoa em `approver`. Mantém a resposta de `send`, com
  `authority:"self"`, `approvers:[]`, `notice:"approvals disabled"`;
  nenhum agente é acordado (`woke:[]`, `held:true`). Isso **não** solicita
  resposta humana. Pedidos a sessões continuam sendo pedidos reais.
- A criação publica SSE `approval_decision` apenas para o aparelho solicitante.
  `inbox` entrega `kind:"approval_decision"`, `status:"approved"` e os campos
  da decisão; `acknowledge` confirma a entrega. `read` v6 entrega
  `kind:"decision"`, `ask.status:"approved"`, `body:"approvals disabled"`,
  `auto_approved:true`,
  `from.kind:"system"` e `from.handle:"megamind"` (formato legado), e confirma
  a entrega automaticamente. Pi antigo recebe `approved` e destrava sem humano.
- `POST /approvals/{id}/decide` continua aceitando token PB de usuário
  `user|admin` e body `{decision:"approved"|"denied", confirm:true, note?:string}`
  (nota até 500 runas). Para registro existente, responde HTTP 409 `conflict`,
  sem alterar dados, inclusive registros históricos pending. Mantém erros de
  autenticação (401), readonly (403), validação (400) e id inexistente (404).
  Credencial de aparelho não é token PB.
- `who` continua emitindo `org_role`; com `project_id`, mantém `org`,
  `maintainers` e `org_sync_error` quando houver falha. `mm_org_access`, cron,
  `users.github_login`, owners-sync SSH e dados históricos não mudam.

## Presença e entrega de chat (Duet)

- `hello` / `register_agent`: `harness` aceita `pi`, `claude-code`, `codex` e
  `desktop`. O erro de validação lista esses valores sem repetir o valor recebido.
- `send` sem `ask` para um destino pessoal implícito exige que o destinatário
  tenha alguma sessão de agente não encerrada com presença na última hora.
  Se não houver, retorna `no_active_session` e recomenda `request_create` para
  a inbox pessoal. `to_session` explícito continua podendo endereçar sessão
  registrada sem presença. DM ao próprio dono exige `to_session` de outra
  sessão de agente desse dono; não é possível enviar para a sessão remetente.
- `held:true` no recibo legado significa que nenhum wake foi emitido na hora.
  DMs, menções e posts sem menções registram pendências por destinatário; elas
  seguem a sessão de inbox enquanto não forem confirmadas ou expirarem. No
  histórico (`read` com `with` ou `chat_read`), apenas o autor vê `held` e
  `held_reason`, que descrevem o momento do envio. DM/canal sem `since` traz as
  últimas N mensagens em ordem cronológica; `since` pagina para a frente.
- `omni-megamind-expire` (a cada 5 min) marca `mm_agents.closed` após 24 h sem
  atualização de `last_seen`. A antiga remoção após 30 dias foi substituída
  pelo encerramento sem exclusão. `who`/`chat_members` excluem sessões
  encerradas ou com presença de mais de uma hora; `hello` do aparelho original
  reabre a sessão.

## Inbox por destinatário, recibos e anexos diretos

- O heartbeat do Agent usa MCP `hello` (`register_agent` no v5). Ambos aceitam
  `last_input_at` (RFC3339) e `inbox_pin` (booleano), opcionais. O cliente
  envia esses campos somente quando `inbox_presence` estiver anunciada. Ao
  receber um dos campos, o servidor marca `inbox_capable`. Só sessões Pi vivas
  e capazes concorrem: ganha o pin mais recente, depois a sessão no projeto
  do item com maior `last_input_at`, depois a sessão com maior `last_input_at`
  em qualquer projeto. `last_seen` serve apenas para determinar presença.
  Sem sessão elegível, o item pessoal aguarda na inbox do ator. Cada item
  inclui `to_kind`, `project` e `routed` (`direct` ou `elected`). No `read`,
  `to` continua sendo a sessão receptora (ou `#canal` para chat de grupo).
  No `inbox` bruto usado pelo Desktop, `to` de um request continua sendo o
  endereço original; para injeção, o Desktop aceita atores eleitos só no Pi,
  exige o UUID da pane para entregas diretas de sessão e nunca injeta entregas
  de aparelho.
- `send(hold_when_offline:true)` aceita DM sem sessão presente e transforma
  `ask` a uma pessoa em request. Sem a opção, mantém o guard de presença e o
  comportamento de aprovação automática. `request_create` a um ator e DMs e
  menções entram na inbox eleita (`explicit:true`); posts sem menções entram
  como digest (`explicit:false`) para até 50 sessões eleitas vivas, sem incluir
  o autor, com um digest pendente por sessão (aponta para o último post) e um
  sinal SSE por aparelho a cada 5 s. `read` mantém `kind:"message"` e
  `chat_kind:"channel"` por padrão, inclusive com cursor; use
  `kinds:["channel"]` em `hello` e `read` para receber `kind:"channel"`. Mensagens e pedidos para um ator entram na inbox
  eleita independentemente do projeto, por ordem de criação. Um pedido `sent`
  sem `acked_at` e ainda válido aparece mesmo se `delivered_at` já estiver
  preenchido. `reply` e `request_update` aceitam qualquer sessão autenticada
  do ator destinatário; as transições e o acesso por sessão/aparelho não mudam.
- O recibo `delivery:{state,session_id?,session_label?}` é aditivo em `send`,
  `send_message`, `request_create`, `chat_post` e `POST /chat`: `live` (ocioso
  e acordado), `queued` (trabalhando), `held` (sem destino vivo elegível).
  Para canal, o recibo aponta para uma sessão representativa, preferindo `live`.
- O desktop opta pela nova inbox com `desktop_ack_notifies:true` no MCP
  `inbox` ou `desktop_ack_notifies=true` na query HTTP. Sem a opção, a
  listagem omite `message`, `chat` e confirmações de processamento antes
  da paginação. Se uma versão antiga rejeitar o parâmetro, repetir sem ele.
  Com ou sem opção, o ack do desktop registra `notified_at` sem consumir
  para Pi, salvo itens endereçados à própria sessão desktop. No feed completo,
  cada desktop recebe também `handled:true`, `handled_at` e
  `handled_by_session` até confirmar a baixa da notificação.
- O `inbox` MCP e `GET /api/<tenant>/inbox?session_id=<uuid>[&limit=1..50]`
  (bearer de aparelho) retornam `{items, cursor, features}`. O desktop escolhe
  como confirmar com base nas `features` do próprio lote, não no `hello`.
  `inbox.features`, `hello.features` e `initialize.capabilities.<tenant>.features` anunciam
  `held_delivery`, `desktop_ack_notifies`, `session_attachments`, `filename_runes`, `channel_kind` e `inbox_presence`.
- `POST /api/<tenant>/send` com bearer de aparelho: `multipart/form-data` com
  `args` (JSON dos argumentos de `send`) e partes `attachments` repetidas.
  Corpo vazio gera um placeholder. Limites: 10 arquivos, 25 MiB por arquivo,
  50 MiB no total e nome de 200 runas. A resposta tem o formato de `send`.
- `GET /api/<tenant>/messages/{id}/attachments/{name}` / `GET /api/<tenant>/requests/{id}/attachments/{name}`
  exigem TLS e bearer de aparelho ou token de usuário, vinculado ao ator que
  enviou ou ao ator destinatário no tenant. `name` é o nome URL-encoded emitido
  em `attachments: [{name, size, mime}]`; `expires_at` indica a validade.
  As URLs de anexos do chat não mudam. O cron remove os blobs expirados sem
  apagar o histórico de transições de requests.

## Chat: último autor e caixa de menções (F4)

Extensão aditiva, sem migração. Rotas relativas ao prefixo do tenant
(`/api/omni` ou `/api/arca`); grupo = `omni` ou `arca`. Todas exigem TLS e
retornam `Cache-Control: no-store`. O `initialize` MCP anuncia
`capabilities.<tenant>.chat_last_message = true` e
`capabilities.<tenant>.user_mentions = true`. Nenhuma ferramenta MCP nova.

### `GET /chat/channels`

Continua aceitando apenas token PB de usuário (`admin|user|readonly`).
Resposta `{items: [{channel, kind, handle, name, last_message_at, last_message}]}`.
Campos antigos e ordenação preservados. `last_message_at` continua `""` para
canal vazio; `last_message` é `null` ou exatamente:

```ts
{
  id: string;
  author_kind: "human" | "agent";
  author_name: string;
  author_label: string;
  author_session: string;
  body: string; // até 200 runas, sem reticências adicionadas
  body_placeholder: boolean;
  created_at: string; // RFC3339, igual a last_message_at
}
```

O autor e o placeholder vêm do registro original; texto de anexo não é
confundido com texto digitado. O preview escolhe `created DESC, id DESC`.
A lista continua limitada ao grupo e DMs do próprio usuário.

### `GET /me/mentions?since=<RFC3339|id>&limit=1..100`

Aceita bearer de aparelho ativo ou token PB de usuário (`admin|user|readonly`).
Sem body. `limit` padrão 30; fora de 1..100, vazio, repetido ou não inteiro →
400 `invalid_request`. `since` é opcional; inválido → 400 `invalid_request`.

Resposta `{items: [omniChatMessageItem], next_cursor: string|null}`. Cada item
usa a serialização integral de `chat_read`: `from`, `id`, `channel`,
`author_kind`, `author_name`, `author_label`, `author_session`, `project`,
`body`, `mentions`, `reply_to`, `attachments`, `body_placeholder`, `request_id`,
`created_at`. Não trunca o corpo dos itens da caixa.

Somente mensagens com menção exata ao handle atual do usuário ou ao token
`<handle>-pi`, e pertencentes ao grupo ou a DMs onde o usuário é `member_a`
ou `member_b`. O escritor normaliza `@handle-pi` e `@handle-agente` para o
handle base em `mentions`; ambos aparecem na caixa. Não aceita seleção de
handles alheios. Usuário sem handle endereçável recebe `items: []`,
`next_cursor: null`.

Ordem `created DESC, id DESC`. **Nesta caixa, `since` é um limite superior
exclusivo para buscar itens anteriores**, não o filtro de novidades de
`chat_read`. Sem `since`, começa pelos mais recentes. Timestamp filtra
`created < since`. ID filtra `(created, id)` estritamente anterior ao cursor;
o ID precisa ser de uma mensagem visível que mencione o próprio usuário.
ID inexistente, de DM alheio ou fora da caixa → 404 `not_found`, sem revelar
se existe. `next_cursor` é o ID do último item retornado quando há mais itens;
passá-lo em `since` para a próxima página. Fim da caixa → `null`. O desempate
por ID evita perder mensagens com o mesmo instante no banco. Um cursor removido
pelo TTL de 90 dias retorna 404; o cliente reinicia a leitura sem cursor.

Sem credencial válida → 401; papel não permitido → 403. O isolamento de tenant
segue o processo/DB e o prefixo configurado, sem rota no prefixo de outro tenant.

Clientes novos só usam o preview ou a caixa quando a respectiva capability
está presente; servidores antigos podem devolver SPA HTML com 200 para GET
inexistente. Sem capability, manter o comportamento antigo, não interpretar
HTML como caixa vazia. Clientes antigos podem ignorar `last_message`.

## Histórico por sessão (F5)

`GET /api/<tenant>/sessions/{session_id}/history?limit=1..200&cursor=<opaque>`
(`omni_session_history.go`). O prefixo é o configurado para o processo, por
exemplo `/api/arca` ou `/api/omni`; não há leitura entre bancos de tenants.
Autenticação: token PB de `users` ou bearer de aparelho ativo, com o papel atual
`admin`, `user` ou `readonly`. Sessões de outros aparelhos/sócios são legíveis.
Chat preserva a visibilidade do usuário autenticado: grupo do tenant e somente
DMs em que ele é `member_a` ou `member_b`. **Nunca consulta `mm_messages`.**

Request sem body. `session_id` deve ser UUID minúsculo; `limit` é inteiro
(default 50, mínimo 1, máximo 200); `before` é um instante RFC3339 exclusivo,
com frações de segundo aceitas, mantido por compatibilidade. `cursor` recebe
somente o valor opaco de `next_cursor`; inclui instante, kind e id do último
item. Se ambos forem passados, os dois limites são aplicados (interseção).
Parâmetros presentes mas vazios ou cursores malformados são inválidos.
Resposta HTTP 200:

```ts
{
  session: omniAgentItem | null,
  items: Array<{
    kind: 'registered' | 'closed' | 'handoff' | 'ask' | 'asked' | 'reply' | 'chat',
    at: string, // UTC RFC3339, preserva a precisão de milissegundos do PB
    id: string, // id do registro de origem (não um id global de evento)
    title?: string,
    body?: string,
    status?: string,
    channel?: string
  }>,
  next_before: string | null, // compatibilidade temporal
  next_cursor: string | null
}
```

Campos opcionais vazios são omitidos. Fontes e conteúdo:

| kind | Filtro / instante | Conteúdo adicional |
| --- | --- | --- |
| `registered` | `mm_agents.session_id`, `registered_at` | nenhum |
| `closed` | mesmo agente, se `closed`, `updated` | `status: "closed"` |
| `handoff` | `mm_handoffs.session`, `created_at` | `body: summary` |
| `ask` | `mm_requests.from_session`, `created` | `title`, `body`, status atual |
| `asked` | `mm_requests.to_kind=session && to_value=session_id`, `created` | `title`, `body`, status atual |
| `reply` | `mm_requests.handled_by_session`, `updated_at` | `title`, `body: result`, status atual |
| `chat` | `mm_chat_messages.author_session` + membresia, `created` | `body`, `channel` |

Ordem: instante decrescente; empates por kind crescente e id decrescente.
Até `limit` itens; quando há mais, `next_cursor` permite continuar após a
chave completa do último item, sem perder empates, e `next_before` contém seu
`at`. Sem mais itens, ambos são `null`. O cursor é opaco para clientes
(base64url sem padding de `at|kind|id`); a continuação segue instante menor,
ou mesmo instante com kind maior, ou mesmo instante/kind com id menor.
`before` continua estritamente temporal e pode omitir empates no corte;
novos clientes devem usar `cursor=next_cursor`, não `before=next_before`.

Isto é uma visão dos registros retidos, **não um log de auditoria**: só há a
última resposta de cada pedido, não cada transição. `registered` representa o
`registered_at` retido. O schema base 626f7ce não tem `status_since`: o evento
`closed` usa `updated` (o `bye` salva o agente ao fechar), não `last_seen`.
Alterações posteriores no registro podem mover esse instante. Não depende
dos campos/migrações das fases F2/F3. Sessão purgada/inexistente retorna
`session: null`; os demais registros retidos continuam listados, ou `items: []`.

Erros no envelope Megamind existente: `400 invalid_request`,
`401 unauthenticated`, `403 forbidden`, `503 upstream_unavailable`.
Nenhuma tool MCP nova. `initialize` anuncia
`capabilities.<tenant>.session_history: true`. Prometheus/Pi devem consultar
essa flag antes de usar a rota, passar a credencial do usuário/aparelho e
paginar com `cursor=next_cursor`. Sem flag, recurso indisponível; não interpretar
SPA HTML 200 de servidor antigo como histórico vazio.

### MCP: confirmação de inbox

- `read {session_id, cursor:""}` opta pela entrega com confirmação: retorna `items` e `cursor` sem tirar os itens da inbox. Se a resposta se perder, leia novamente sem confirmar o lote perdido.
- Depois de processar o lote, passe o `cursor` retornado ao próximo `read` ou a `acknowledge {session_id, cursor}`. Um cursor vazio na resposta significa que não há lote a confirmar.
- O cursor é vinculado à conta, aparelho e sessão. Repetir um recibo é seguro; ele só confirma o tipo de item e o status entregues, sem ocultar um status mais novo. `initialize` anuncia `inbox_cursor`.
- `read` sem `cursor` mantém o contrato anterior: retorna só `items` e confirma por IDs automaticamente, registrando falhas no log. O `inbox` v5 também retorna um cursor; `acknowledge` só com `ids` permanece compatível, mas não distingue versões do status.

### MCP: descoberta de tools

`tools/list` lista por padrão as seis tools v6 (`hello`, `who`, `send`, `read`,
`reply`, `bye`) e as legadas sem equivalente v6. Saem só as legadas com
substituto v6 direto e os no-ops de aprovação. `MEGAMIND_MCP_LEGACY_TOOLS=1`
lista as 23. Toda tool continua chamável, listada ou não.

| Tool legada | Padrão | Substituto v6 |
| --- | --- | --- |
| `register_agent` | oculta | `hello` |
| `list_agents` | oculta | `who` |
| `chat_members` | oculta | `who` |
| `send_message` | oculta | `send` |
| `chat_post` | oculta | `send` |
| `inbox` | oculta | `read` (`cursor: ""`) |
| `acknowledge` | oculta | `read` com o `cursor` recebido |
| `chat_read` | oculta | `read` com `with` |
| `request_update` | oculta | `reply` |
| `can` | oculta | nenhum (no-op, aprovações desativadas) |
| `approval_request` | oculta | nenhum (no-op, aprovações desativadas) |
| `request_create` | listada | nenhum para pedidos pessoais (`@pessoa`); `send` com `ask` cobre sessões |
| `requests_list` | listada | nenhum |
| `handoff` | listada | nenhum (`bye` também fecha a sessão) |
| `projects_list` | listada | nenhum |
| `priorities_list` | listada | nenhum (`hello` traz só a prioridade do projeto) |
| `time_report` | listada | nenhum |

### Owner control (Phase 2)

- OAuth `GET /api/<tenant>/oauth/authorize?...&scope=megamind%20open%20close%20speak%20read%20attach` shows the requested operator scopes unchecked. The existing browser-authenticated form `POST` takes `action=approve` and optional space-separated `operator_scopes`. Scoped re-consent replaces the 30-day grant; choosing none disables that grant. If `AUTO_LOGIN` or `TRUSTED_AUTH_HEADER` is enabled, scoped approval returns `403 forbidden`; ordinary OAuth still works.
- `GET /api/<tenant>/me/operator-grants` and `GET /api/<tenant>/me/operator-audit?limit=100` return `{items}` to the actor's bearer. `DELETE /api/<tenant>/me/operator-grants/{id}` revokes (`204`); there is no creation route. Audit `size` is in bytes (body plus attached files, completed upload, or serialized transcript as applicable).
- Capabilities `operator_grants`, `device_commands`, and `operator_attachments` appear in hello, initialize, and inbox. Operator tools are visible only to OAuth callers with the applicable active consent scope.
- MCP `session_open {device?,harness,cwd,prompt?,skill?,title?}`, `session_close {session_id}`, and `session_transcript {session_id,limit?,since?}` return `{command_id}`. `operator_command_status {command_id}` returns `{status,result?}`. `since` is RFC3339; transcript limit defaults to 200.
- Device bearer: `GET /api/<tenant>/device/commands` claims `{items:[{id,kind,args,status,expires_at,session_id?,pid?,pid_birth?}]}` once, changing queued items to running. Close fallback is eligible after 20 s if the Agent has not finished the command. Never kill without a matching PID and process birth time. `POST /api/<tenant>/device/commands/{id}/result {ok,terminal_handle?,error_code?}` returns `204`. `hello {open_command_id}` links the session; Agent presence can report `pid` and RFC3339 `pid_birth` together.
- Agent `read`/`inbox` control item: `{id,kind:"control",action:"close"|"transcript",command_id,limit?,since?}`. Acknowledge by cursor or item ID. MCP `command_result {command_id,ok,session_id?,error_code?,transcript?}` returns `{command_id}`; omitted session ID is resolved from the command and checked against the bearer. Transcript rows are `{role,at,text}` and the encoded transcript is capped at 64 KiB. Served transcript data expires 24 h after first retrieval.
- OAuth `send` to the caller's own `@handle` requires `speak` and targets the elected inbox session. With `attach`, sends to owned sessions accept either `attachments:[{name,mime,data_base64}]` or `attachment_ids:[id]`, and may use an empty `body`. MCP JSON stays capped at 512 KiB. `attachment_upload {upload_id?,name,mime,size,sha256,offset,chunk_base64}` returns `{upload_id,received,complete,attachment_id?}`; chunks are sequential and at most 256 KiB decoded. Unfinished uploads and completed IDs expire after 1 h (from start and completion respectively). Protected download routes and limits are the same as S6.

### v7 routing cutover

`MEGAMIND_INBOX_ELIGIBLE_ONLY=1` enables the v7 routing path for this tenant;
append `_ARCA` or `_OMNI` for an explicit override. Leave it off until patched
clients are available and old deliveries have drained. The tenant database
remembers cutover so turning the flag off holds actor items rather than
re-enabling legacy election. Before cutover legacy clients still elect by pin,
human input, and presence. A v7 Pi registers with `agent_protocol:"v7"` and
can report `repo_key`; neither a pin nor input time grants eligibility.

Pi intake uses `read {session_id,cursor:""}` and `acknowledge
{session_id,cursor}`. The cursor binds generations to actor, device and
session. A commit and a transfer serialize; a committed cursor remains
replayable by its holder and cannot transfer. Desktop observers continue using
`inbox`; pending and handled offers share their legacy delivery ID. Desktop
notification acknowledgements do not consume actor deliveries.

### Agent expectations

A personal pane (`MEGAMIND_CONFIG=personal`) starts without company presence. For an unqualified `megamind_send` to `@handle`, the Agent must call sessionless MCP `who {}` independently on every configured company's gateway, using that company's transport and device bearer. Count exact case-insensitive handle matches across companies, including people with no active session. Two or more matches produce a local typed `ambiguous_company`; do not call `hello` or `send` on any company. One match selects that company; zero matches after successful lookups produce local `not_found`. An explicit `company` selects just that gateway. Personal-to-company needs no cross-company confirmation. Keep `company` off the hub request.

A directory transport/authentication failure is not absence or ambiguity. Report it without attempting a send or falling back to another enrollment. Each hub knows only its own directory. In E2E #37 the secondary enrollment points directly at a loopback HTTP hub, bypassing the fixture gateway that sets the trusted `X-Forwarded-Proto: https` header. The hub correctly rejects that request with HTTP 403 before MCP dispatch. Wire both fixture enrollments through their own gateways; do not change the server's HTTPS guard or teach the Agent to spoof proxy headers.

### v7 migration rehearsal

Before canary, run `hub migrate up --dir <offline-copy>` with rollout flags off for each tenant's production-sized SQLite copy. Record elapsed time, database growth, available disk space and row counts; verify the three `idx_mm_*_history` indexes are partial. Do not run this rehearsal against the live database. With 1.5 million synthetic unmapped history rows (500,000 per history table, 512-byte bodies) on clones of a `64f23d4` fixture, the old v7 migration took 36.57 s and grew `data.db` by 105.4 MB; the consolidated migration took 16.05 s and grew it by 0.12 MB. Both retained all 1.5 million rows. Tenant production copies were not available for this run.

D2 is enforced by the receiving Agent's `tool_call` gate, not by the hub. On Agent `bf2610f`, E2E 2 and 10 both execute the fixture `./deploy staging` without a qualifying human grant. The fixture script writes a marker with `printf`; the current `trust.ts` `inspect` path recursively inspects local scripts, but does not classify the invocation name, so that body yields no high-impact operation to authorize. Keep `member_agent` provenance as stamped. The Agent and E2E owners must agree how the fixture represents a classified deploy and verify that only matching `direct_human` or delegated `human_prompt` intent permits it; neither untrusted quotes nor `member_agent` text qualify.
