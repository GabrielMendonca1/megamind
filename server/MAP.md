# MAP: a API de uma empresa

Para quem vai mexer no servidor. Comandos, dados e configuração:
[README.md](README.md). O desenho: [docs/one-server.md](../docs/one-server.md).
Um processo Go serve as contas (`internal/account`, `server.db`) e uma
`megamind.Company` por empresa (`internal/megamind`, `companies/<slug>/data.db`,
um app PocketBase cada). Abaixo, `omni` é um exemplo de slug.

| Área | Caminho | Código |
| --- | --- | --- |
| Conta: entrar, sair, senha, membros, convites, GitHub, área pessoal | `/login`, `/app`, `/companies/{slug}`, `/api/me…`, `/api/companies…` | `internal/account/` |
| Tokens do `mm` (OIDC) | `/authorize`, `/token`, `/.well-known/…` | `internal/account/identity.go` |
| Agentes pessoais (Duet, Muse…): conexão, ferramentas, skills, eventos | `/mcp`, `/register`, `/authorize`, `/token`, `/api/me/agents` | `internal/account/agents*.go`, `internal/megamind/connection.go` |
| VMs, Mac e WhatsApp (opcionais) | `/mcp`, `/pessoal/mcp` | `internal/remote/`, `internal/account/agents_machines.go` |
| Instalar o `mm` | `/install.sh`, `/install.ps1`, `/mm/…` | `internal/account/releases.go` |
| Computadores da pessoa e código de aparelho | `/companies/{slug}/devices`, `/api/omni/devices*` | `devices_page.go`, `omni_devices*.go` |
| Megamind dos agentes (MCP) | `POST /api/omni/mcp` | `mcp_tools.go`, `omni_mcp.go`, `omni_v8*.go` (handlers), `omni_can.go` (permissão única), `omni_board.go`, `omni_claims.go`; catálogo em `contract/mcp-tools.json` |
| Mensagens, pedidos, recibos | `/api/omni/chat*`, `/send`, `/me/requests*` | `items*.go`, `omni_chat*.go`, tabelas `items`, `receipts`, `events` |
| Board da empresa: tarefas, notas, threads, ofertas a sessões ociosas | `GET /api/omni/board`, `GET /api/omni/board/{id}`, `PUT /api/omni/board/offers`, `POST /api/omni/send` (JSON, `to: "board"`) | `company_board*.go`; um item com `place` `board`, sem destinatário |
| Clientes, leads e MRR, só para os donos | `/companies/{slug}/customers`, tool `customers` | `customers.go`, `customers_page.go`; `docs/design/customers.md` |
| Eventos (SSE) | `/api/omni/events` | `omni_events.go`, `events.go` |
| Feed do Desktop antigo | `/api/omni/desktop/updates/<canal>/<arquivo>` | `omni_desktop_updates.go` |
| Telemetria do app | `POST /api/omni/telemetry` (`docs/TELEMETRY.md`) | `omni_telemetry.go` |
| Projetos | `/api/omni/projects*` | `omni_projects*.go` |
| Prioridades (STATUS.md dos repos) | tool MCP `list_projects` | `omni_priorities*.go` |

## Nomes e contrato com os clientes

Rotas em `/api/<slug>`, tabelas `mm_*` e `items`/`receipts`/`events`, canal de
grupo com o nome do slug (reservado como handle), `serverInfo.name =
<slug>-megamind`, capability com a chave do slug. Quem consome: `mm`, o Agent,
os agentes pessoais e conectores MCP. Uma mudança de rota, nome de tool ou dessas
chaves passa por `contract/`.

## Pedidos por usuário (F2)

Contrato aditivo anunciado por `initialize.result.capabilities.<tenant>.user_requests = true`
(`omni` ou `arca`). Rotas sob o prefixo do tenant, `/api/omni` ou `/api/arca`.
`omniPrincipal` aceita `Authorization: Bearer <credencial de aparelho ativo>` **ou**
a sessão do navegador, relendo o usuário e seu papel em cada chamada.
`readonly` pode listar; somente `admin|user` pode responder. Não há override de admin:
só o usuário cujo id é `to_owner` pode responder. O banco/processo é isolado por tenant.

### Listar

`GET /me/requests?box=inbox|outbox|all&status=<status>|open|closed&cursor=<cursor>&limit=1..100`

- `box` padrão `read_inbox`: `to_owner = user.Id`; `outbox`: `from_owner = user.Id`;
  `all`: união sem duplicatas. Inclui todas as sessões/aparelhos, inclusive encerrados.
- `get_status` ausente: todos; `open`: `sent|accepted|in_progress`;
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
`{"status":"accepted|declined|in_progress|done|failed|cancelled", "result":"texto opcional"}`.
`cancelled` é só de quem enviou. Numa tarefa do board responde qualquer membro que a vê
(`docs/design/company-board.md`); quem perde a corrida recebe `409 already_taken` com `taken_by`.
`result` tem até 8192 bytes, sem NUL; campo desconhecido/JSON extra é rejeitado.
Resposta 200: `RequestItem` diretamente (sem envelope).

A mesma `omniRequestTransition` serve a rota e o tool MCP `reply_request`:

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

Na inbox antiga o solicitante recebe `reply_request`. No `read_inbox`, uma resposta da
rota aparece como `kind=reply`, com `from.kind` igual a `human` para `session` e
`agent` para `device`. O handle vem do dono, o nome fica persistido e não há
`session_id`. A migração aditiva `omni_zz_megamind_request_reply_via.go` mantém
`reply_via` vazio nas respostas antigas, que conservam o rótulo anterior. SSE mantém payload `{kind,id}`:
criação (`request`) acorda o destino e todos os aparelhos ativos de `to_owner`;
atualização (`reply_request`) acorda a sessão solicitante e os aparelhos ativos de
`to_owner` e `from_owner`, uma vez por aparelho. Mensagens comuns não mudam.

Erros JSON: `{"error":{"code":"...","message":"..."}}`:
400 `invalid_request`, 401 `unauthenticated`, 403 `forbidden`,
404 `not_found`, 409 `conflict`, 503 `upstream_unavailable`.
O `conflict` de resposta (HTTP ou MCP) inclui `error.detail` com `reason`
(`closed`, `expired` ou `transition`), `get_status` atual e `allowed` (lista vazia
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
`get_status` por sessão como fallback. Reenviar cursores opacos; responder pela
rota nova e reler a lista ao receber os hints SSE. Num servidor antigo, GET desconhecido
pode retornar SPA com 200 HTML: não tratar isso como lista JSON vazia. Pi não precisa mudar.

## Presença: cwd e instante de estado (F3)

Em `POST /api/{tenant}/mcp` (`tenant = omni|arca`), `initialize` anuncia
`capabilities.<tenant>.agent_cwd = true`. Clientes novos só enviam `cwd` quando
essa capability existe; clientes antigos continuam funcionando sem alterações.

- `hello` e `hello` aceitam `cwd?: string`: até 512 runas após trim,
  sem caracteres Unicode de controle (incluindo NUL), com caminhos Windows
  (`C:\…`, UNC) e POSIX aceitos. É metadado de exibição, não acesso ao filesystem.
  Omissão preserva o anterior; string vazia ou espaços limpam. Inválido retorna
  `invalid_request`. Demais argumentos e autenticação de aparelho não mudam;
  uma sessão só pode ser renovada pelo aparelho que a criou.
- `hello`, `list_sessions.items[]` e `hello.session` acrescentam
  `cwd: string` e `status_since: string|null`. `who.people[].sessions[]` e
  `list_sessions.items[].sessions[]` acrescentam os mesmos campos.
- `status_since` é UTC RFC3339 com precisão fracionária quando disponível,
  carimbado **somente pelo servidor** no primeiro registro, transição explícita
  idle↔working, reabertura de sessão fechada, `bye` e expiração pelo cron. Heartbeats, mudanças de cwd
  e envelhecimento automático para recent não mudam o instante. Os valores de
  `get_status` existentes permanecem inalterados em cada tool.
- Migração `omni_megamind_agent_cwd.go`: `mm_agents.cwd` (text, Max 512) e
  `mm_agents.status_since` (date), opcionais, com down. Registros anteriores
  têm cwd vazio e instante null até uma transição real; não há backfill fictício.
  `bye` mantém a resposta `{id}` e fecha a sessão com o instante persistido.

## Presença: aparelho da sessão (R2-2)

O `initialize` anuncia `capabilities.<tenant>.session_device = true` em Omni
e ARCA. Cada entrada em `who.people[].sessions[]` e
`list_sessions.items[].sessions[]` inclui `device_id` (`mm_agents.device`) e
`device_label` (o `mm_devices.label` atual, ou `""` se indisponível). Os dois
campos são strings; não há novos argumentos, migração ou outros dados do
aparelho na resposta. `same_device` no `list_sessions` continua disponível por sessão.

Em `delegate_task`, use `to` com o UUID de outra sessão do mesmo aparelho
(inclusive entre projetos). No inbox MCP, a entrega por UUID é exclusiva
daquela sessão; o pedido também aparece em `/me/requests` do dono da sessão
de destino, que pode respondê-lo.
O UUID da própria sessão e `device:<id>` do próprio aparelho continuam
retornando `invalid_request`. O argumento `project_id` é o projeto do pedido
(por padrão, o de origem), não um seletor de sessão de destino.

## Build e teste

`GOTOOLCHAIN=go1.26.3 go test -tags testing ./...` em `server/`. Go 1.27 quebra
o PocketBase. Migrações em `internal/migrations` rodam quando a empresa abre.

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
401; a sessão do navegador não substitui a credencial de aparelho. PUT/DELETE recusam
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
| `MEGAMIND_OWNERS_SYNC_TOKEN` |  Token estático exclusivo da VM, comparado em tempo constante. Vazio/ausente desabilita a rota com 404; bearer errado/ausente retorna 401. |
| `MEGAMIND_SSH_HOST` |  Sem valor padrão; configure o host SSH do seu servidor. Usado pelo profile e pela exportação de owners. |
| `MEGAMIND_OWNERS_SYNC_SNAPSHOT_TTL` |  Duração Go positiva (`30m`, `2h`); vazio/ausente usa `2h`. Valor inválido faz a exportação retornar 503. |
| `OWNERS_SYNC_ALLOWED_ORGS` | No script da VM, em `/etc/megamind/owners-sync.env` ou no ambiente. Lista separada por espaços, padrão `arca-tech-ltda omni-ogtech`. |
| `OWNERS_SYNC_MAX_REVOKE_RATIO` | No script da VM, em `/etc/megamind/owners-sync.env` ou no ambiente. Fração máxima (0 a 1, padrão `0.5`) dos owners gerenciados atuais que uma execução pode revogar; acima disso aborta sem mudanças, salvo `--force`. |

O valor da empresa (`<SLUG>_…`) prevalece sobre `MEGAMIND_…`.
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

## Org access

`GITHUB_ORG` e `GITHUB_TOKEN` da empresa ([README.md](README.md#settings)); sem
valor padrão.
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
Só o servidor lê e escreve.
Seed: preencher `users.github_login` (opcional, `^[A-Za-z0-9-]{1,39}$`) com
`megamind admin <slug>`. Logins duplicados (sem distinguir maiúsculas)
invalidam ambos os snapshots (`unknown` + `error`), sem permissões de repo.
Não criar snapshots manualmente. O cron `omni-org-access-sync` roda
`*/10 * * * *`, inclusive sem fonte de projetos, com uma passagem no boot.
Falhas preservam o último snapshot e registram `error`. O sync permanece ativo
para owners-sync SSH (`GET /owners/ssh-keys`) e os campos informativos de `list_sessions`;
não controla aprovações nem níveis de autoridade. Todos os sócios têm o mesmo
acesso às ações; autenticação, isolamento por usuário/tenant e restrições de
credenciais readonly continuam em vigor.

Contrato de compatibilidade para Pi/Prometheus (prefixo `/api/omni` ou `/api/arca`):

- As ferramentas MCP `can` e `approval_request` foram removidas com a
  superfície legada.
- `send_message` com `ask: true` para `@pessoa` cria um pedido acompanhado
  (`wait_for`), respondido com `reply_request` em uma chamada.
- `list_sessions` continua emitindo `org_role`; com `project_id`, mantém `org`,
  `maintainers` e `org_sync_error` quando houver falha. `mm_org_access`, cron,
  `users.github_login`, owners-sync SSH e dados históricos não mudam.

## Presença e entrega de chat

- `hello` / `hello`: `harness` aceita `pi`, `claude-code`, `codex` e
  `desktop`. O erro de validação lista esses valores sem repetir o valor recebido.
- `send_message` sem `ask` para um destino pessoal implícito exige que o destinatário
  tenha alguma sessão de agente não encerrada com presença na última hora.
  Se não houver, retorna `no_active_session` e recomenda `delegate_task` para
  a inbox pessoal. `to_session` explícito continua podendo endereçar sessão
  registrada sem presença. DM ao próprio dono exige `to_session` de outra
  sessão de agente desse dono; não é possível enviar para a sessão remetente.
- `held:true` no recibo legado significa que nenhum wake foi emitido na hora.
  DMs, menções e posts sem menções registram pendências por destinatário; elas
  seguem a sessão de inbox enquanto não forem confirmadas ou expirarem. No
  histórico (`read_inbox` com `with` ou `read_inbox`), apenas o autor vê `held` e
  `held_reason`, que descrevem o momento do envio. DM/canal sem `since` traz as
  últimas N mensagens em ordem cronológica; `since` pagina para a frente.
- `omni-megamind-expire` (a cada 5 min) marca `mm_agents.closed` após 24 h sem
  atualização de `last_seen`. A antiga remoção após 30 dias foi substituída
  pelo encerramento sem exclusão. `list_sessions`/`list_sessions` excluem sessões
  encerradas ou com presença de mais de uma hora; `hello` do aparelho original
  reabre a sessão.

## Inbox por destinatário, recibos e anexos diretos

- O heartbeat do Agent usa MCP `hello` (`hello` no v5). Ambos aceitam
  `last_input_at` (RFC3339) e `inbox_pin` (booleano), opcionais. O cliente
  envia esses campos somente quando `inbox_presence` estiver anunciada. Ao
  receber um dos campos, o servidor marca `inbox_capable`. Só sessões Pi vivas
  e capazes concorrem: ganha o pin mais recente, depois a sessão no projeto
  do item com maior `last_input_at`, depois a sessão com maior `last_input_at`
  em qualquer projeto. `last_seen` serve apenas para determinar presença.
  Sem sessão elegível, o item pessoal aguarda na inbox do ator. Cada item
  inclui `to_kind`, `project` e `routed` (`direct` ou `elected`). No `read_inbox`,
  `to` continua sendo a sessão receptora (ou `#canal` para chat de grupo).
  No `read_inbox` bruto usado pelo Desktop, `to` de um request continua sendo o
  endereço original; para injeção, o Desktop aceita atores eleitos só no Pi,
  exige o UUID da pane para entregas diretas de sessão e nunca injeta entregas
  de aparelho.
- `send_message(hold_when_offline:true)` aceita DM sem sessão presente e transforma
  `ask` a uma pessoa em request. Sem a opção, mantém o guard de presença e o
  comportamento de aprovação automática. `delegate_task` a um ator e DMs e
  menções entram na inbox eleita (`explicit:true`); posts sem menções entram
  como digest (`explicit:false`) para até 50 sessões eleitas vivas, sem incluir
  o autor, com um digest pendente por sessão (aponta para o último post) e um
  sinal SSE por aparelho a cada 5 s. `read_inbox` mantém `kind:"message"` e
  `chat_kind:"channel"` por padrão, inclusive com cursor; use
  `kinds:["channel"]` em `hello` e `read_inbox` para receber `kind:"channel"`. Mensagens e pedidos para um ator entram na inbox
  eleita independentemente do projeto, por ordem de criação. Um pedido `sent`
  sem `acked_at` e ainda válido aparece mesmo se `delivered_at` já estiver
  preenchido. `reply_request` e `reply_request` aceitam qualquer sessão autenticada
  do ator destinatário; as transições e o acesso por sessão/aparelho não mudam.
- O recibo `delivery:{state,session_id?,session_label?}` é aditivo em `send_message`,
  `send_message`, `delegate_task`, `send_message` e `POST /chat`: `live` (ocioso
  e acordado), `queued` (trabalhando), `held` (sem destino vivo elegível).
  Para canal, o recibo aponta para uma sessão representativa, preferindo `live`.
- O desktop opta pela nova inbox com `desktop_ack_notifies:true` no MCP
  `read_inbox` ou `desktop_ack_notifies=true` na query HTTP. Sem a opção, a
  listagem omite `message`, `chat` e confirmações de processamento antes
  da paginação. Se uma versão antiga rejeitar o parâmetro, repetir sem ele.
  Com ou sem opção, o ack do desktop registra `notified_at` sem consumir
  para Pi, salvo itens endereçados à própria sessão desktop. No feed completo,
  cada desktop recebe também `handled:true`, `handled_at` e
  `handled_by_session` até confirmar a baixa da notificação.
- O `read_inbox` MCP e `GET /api/<tenant>/inbox?session_id=<uuid>[&limit=1..50]`
  (bearer de aparelho) retornam `{items, cursor, features}`. O desktop escolhe
  como confirmar com base nas `features` do próprio lote, não no `hello`.
  `inbox.features`, `hello.features` e `initialize.capabilities.<tenant>.features` anunciam
  `held_delivery`, `desktop_ack_notifies`, `session_attachments`, `filename_runes`, `channel_kind` e `inbox_presence`.
- `POST /api/<tenant>/send` com bearer de aparelho: `multipart/form-data` com
  `args` (JSON dos argumentos de `send_message`) e partes `attachments` repetidas.
  Corpo vazio gera um placeholder. Limites: 10 arquivos, 25 MiB por arquivo,
  50 MiB no total e nome de 200 runas. A resposta tem o formato de `send_message`.
- `GET /api/<tenant>/messages/{id}/attachments/{name}` / `GET /api/<tenant>/requests/{id}/attachments/{name}`
  exigem TLS e bearer de aparelho ou sessão do navegador, vinculado ao ator que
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

Aceita apenas a sessão do navegador (`admin|user|readonly`).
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

Aceita bearer de aparelho ativo ou a sessão do navegador (`admin|user|readonly`).
Sem body. `limit` padrão 30; fora de 1..100, vazio, repetido ou não inteiro →
400 `invalid_request`. `since` é opcional; inválido → 400 `invalid_request`.

Resposta `{items: [omniChatMessageItem], next_cursor: string|null}`. Cada item
usa a serialização integral de `read_inbox`: `from`, `id`, `channel`,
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
`read_inbox`. Sem `since`, começa pelos mais recentes. Timestamp filtra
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
Autenticação: sessão do navegador ou bearer de aparelho ativo, com o papel atual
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
| `post_note` | `mm_handoffs.session`, `created_at` | `body: summary` |
| `ask` | `mm_requests.from_session`, `created` | `title`, `body`, status atual |
| `asked` | `mm_requests.to_kind=session && to_value=session_id`, `created` | `title`, `body`, status atual |
| `reply_request` | `mm_requests.handled_by_session`, `updated_at` | `title`, `body: result`, status atual |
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

- `read_inbox {session_id, cursor:""}` opta pela entrega com confirmação: retorna `items` e `cursor` sem tirar os itens da inbox. Se a resposta se perder, leia novamente sem confirmar o lote perdido.
- Depois de processar o lote, passe o `cursor` retornado ao próximo `read_inbox` ou a `read_inbox {session_id, cursor}`. Um cursor vazio na resposta significa que não há lote a confirmar.
- O cursor é vinculado à conta, aparelho e sessão. Repetir um recibo é seguro; ele só confirma o tipo de item e o status entregues, sem ocultar um status mais novo. `initialize` anuncia `inbox_cursor`.
- `read_inbox` sem `cursor` mantém o contrato anterior: retorna só `items` e confirma por IDs automaticamente, registrando falhas no log. O `read_inbox` v5 também retorna um cursor; `read_inbox` só com `ids` permanece compatível, mas não distingue versões do status.

### MCP: descoberta de tools

O hub serve o subconjunto de empresa do catálogo único `contract/mcp-tools.json`
(cópia em `internal/megamind/mcp_catalog.json`, código em `mcp_tools.go`): os
mesmos nomes, schemas e anotações que o `mm` serve. O `tools/list` é filtrado
por chamador: membro readonly vê só as tools de leitura; `start_session`,
`steer_session` e `stop_session` pedem controle de sessão (grant OAuth ou
aparelho com controle ligado); `list_spaces`, `read_space` e `set_space_work`
pedem `MEGAMIND_SPACE_SESSIONS`. `?read_only=true` e `?toolsets=read,write,sessions,board,spaces`
estreitam a lista. A sessão do chamador vem em `_meta["megamind/session_id"]`,
nunca como argumento. `hello`, `bye`, `time_report`, `command_result` e
`attachment_upload` são chamáveis por runtimes e nunca listados.

Nomes antigos (v6, v8 e os legados) são aceitos só em `tools/call`, por uma
tabela de aliases (`omniMCPAliases`) que os leva às tools novas. `/api/health`
mostra `mcp_aliases`: chamadas por nome antigo desde a primeira contagem. Um
alias com zero chamadas por 7 dias sai da tabela.

### Owner control (Phase 2)

- OAuth `GET /api/<tenant>/oauth/authorize?...&scope=megamind%20open%20close%20speak%20read%20attach` shows the requested operator scopes unchecked. The existing browser-authenticated form `POST` takes `action=approve` and optional space-separated `operator_scopes`. Scoped re-consent replaces the 30-day grant; choosing none disables that grant.
- `GET /api/<tenant>/me/operator-grants` and `GET /api/<tenant>/me/operator-audit?limit=100` return `{items}` to the actor's bearer. `DELETE /api/<tenant>/me/operator-grants/{id}` revokes (`204`); there is no creation route. Audit `size` is in bytes (body plus attached files, completed upload, or serialized transcript as applicable).
- Capabilities `operator_grants`, `device_commands`, and `operator_attachments` appear in hello, initialize, and inbox. Operator tools are visible only to OAuth callers with the applicable active consent scope.
- MCP `start_session {device?,harness,cwd,prompt?,skill?,title?}`, `stop_session {session_id}`, and `read_session {session_id,limit?,since?}` return `{command_id}`. `wait_for {command_id}` returns `{status,result?}`. `since` is RFC3339; transcript limit defaults to 200.
- Device bearer: `GET /api/<tenant>/device/commands` claims `{items:[{id,kind,args,status,expires_at,session_id?,pid?,pid_birth?}]}` once, changing queued items to running. Close fallback is eligible after 20 s if the Agent has not finished the command. Never kill without a matching PID and process birth time. `POST /api/<tenant>/device/commands/{id}/result {ok,terminal_handle?,error_code?}` returns `204`. `hello {open_command_id}` links the session; Agent presence can report `pid` and RFC3339 `pid_birth` together.
- Agent `read_inbox`/`read_inbox` control item: `{id,kind:"control",action:"close"|"transcript",command_id,limit?,since?}`. Acknowledge by cursor or item ID. MCP `command_result {command_id,ok,session_id?,error_code?,transcript?}` returns `{command_id}`; omitted session ID is resolved from the command and checked against the bearer. Transcript rows are `{role,at,text}` and the encoded transcript is capped at 64 KiB. Served transcript data expires 24 h after first retrieval.
- OAuth `send_message` to the caller's own `@handle` requires `speak` and targets the elected inbox session. With `attach`, sends to owned sessions accept either `attachments:[{name,mime,data_base64}]` or `attachment_ids:[id]`, and may use an empty `body`. MCP JSON stays capped at 512 KiB. `attachment_upload {upload_id?,name,mime,size,sha256,offset,chunk_base64}` returns `{upload_id,received,complete,attachment_id?}`; chunks are sequential and at most 256 KiB decoded. Unfinished uploads and completed IDs expire after 1 h (from start and completion respectively). Protected download routes and limits are the same as S6.

### Agent expectations

A personal pane (`MEGAMIND_CONFIG=personal`) starts without company presence. For an unqualified `megamind_send` to `@handle`, the Agent must call sessionless MCP `list_sessions {}` independently on every configured company's gateway, using that company's transport and device bearer. Count exact case-insensitive handle matches across companies, including people with no active session. Two or more matches produce a local typed `ambiguous_company`; do not call `hello` or `send_message` on any company. One match selects that company; zero matches after successful lookups produce local `not_found`. An explicit `company` selects just that gateway. Personal-to-company needs no cross-company confirmation. Keep `company` off the hub request.

A directory transport/authentication failure is not absence or ambiguity. Report it without attempting a send or falling back to another enrollment. Each hub knows only its own directory. In E2E #37 the secondary enrollment points directly at a loopback HTTP hub, bypassing the fixture gateway that sets the trusted `X-Forwarded-Proto: https` header. The hub correctly rejects that request with HTTP 403 before MCP dispatch. Wire both fixture enrollments through their own gateways; do not change the server's HTTPS guard or teach the Agent to spoof proxy headers.

