# Contrato Megamind MCP/HTTP v6

Este documento descreve o contrato direto entre o hub (`server/`) e os clientes
(Pi, Prometheus, Claude Code/Codex via MCP HTTP). São JSON Schemas versionados e
testes que sobem o binário real do hub num diretório temporário, sem mocks. O
[broker](../broker/README.md) expõe um contrato agregado, com IDs prefixados por
empresa.

| Item | Valor |
| --- | --- |
| Versão do contrato | `6.0.0` (`manifest.json`) |
| Protocolo MCP | `2025-03-26`, JSON-RPC por `POST /api/<tenant>/mcp`, sem estado |
| `initialize.serverInfo.version` | `"6"` |
| Flags exigidas em `capabilities.<tenant>` | `core: 6`, `inbox_cursor: true`, `user_requests: true` |
| Fonte da implementação | `server/internal/megamind/omni_gateway.go` (tabela `omniTools`), `omni_core.go`, `omni_conversation.go`, `omni_store.go`, `omni_user_requests.go`, `omni_devices.go` |

## Layout

```text
contract/
  manifest.json            versão, tools listadas, ocultas e datas de remoção propostas
  schema/
    common.schema.json     ids, endereços, limites, RequestItem
    error.schema.json      {"error":{code,message,detail?}} (HTTP e isError do MCP)
    read.schema.json       envelopes de read: items, cursor, item, from.kind
    http.schema.json       initialize, tools/list, tools/call, matrícula, rotação, /me/requests
    tools/<tool>.input.schema.json   argumentos das 12 tools listadas
    tools/<tool>.output.schema.json  resultado das 12 tools listadas e de chat_members
  tests/
    validator.ts           validador JSON Schema (subconjunto 2020-12), sem dependências
    hub.ts                 sobe o hub e provisiona superuser, usuários e aparelhos
    schemas.test.ts        checagem estática dos schemas
    contract.test.ts       cenários contra o servidor real
  run.sh                   build do hub (e do site, se faltar) + bun test
```

## Rodar

```bash
bash contract/run.sh                                  # compila server/ e testa
MEGAMIND_CONTRACT_BIN=/caminho/hub bash contract/run.sh   # reusa um binário
CONTRACT_KEEP_DIR=1 bash contract/run.sh              # mantém dados e hub.log
```

Requer Go (`GOTOOLCHAIN` padrão `go1.26.3`) e bun. O `go build` exige
`server/internal/site/dist`; `run.sh` compila o site se ele não existir. Os
testes não acessam a rede: o hub recebe um ambiente limpo (sem token GitHub,
catálogo `projects.json` local) e escuta só em `127.0.0.1`.

O provisionamento segue `docs/INSTALAR.md`, sem passo humano: `superuser upsert`
pela CLI; usuários por `POST /api/collections/users/records` com o token do
superuser; cada aparelho escolhe o bearer, inicia a matrícula com o hash, o dono
aprova o código com o próprio token PocketBase e o aparelho faz poll. As rotas
`/api/omni/*` exigem TLS: o hub roda com `OMNI_TRUSTED_PROXY_CIDRS=127.0.0.1/32`
e os testes enviam `X-Forwarded-Proto: https`, como o proxy faz.

## Tools listadas

`tools/list` devolve exatamente estas 12, em ordem alfabética:

| Tool | Camada | Escrita (readonly recebe `forbidden`) |
| --- | --- | --- |
| `hello`, `send`, `read`, `reply`, `bye` | núcleo v6 | sim (`read` confirma a caixa) |
| `who` | núcleo v6 | não |
| `request_create`, `handoff`, `time_report` | legada sem substituto | sim |
| `requests_list`, `projects_list`, `priorities_list` | legada sem substituto | não |

`request_create` é o único pedido rastreável a uma pessoa: aceita `@handle`,
grava `to = actor:pb:<id>` e o pedido chega a `GET /me/requests` da pessoa.
`send` com `ask` a uma pessoa cria a decisão legada já aprovada, não uma pergunta.
Para endereçar outra sessão, use o UUID dela, mesmo quando estiver no mesmo
aparelho e em outro projeto. O próprio UUID e `device:<id>` do próprio aparelho
retornam `invalid_request`. O argumento `project_id` não seleciona a sessão de destino.

Com `capabilities.<tenant>.session_device: true`, `who.people[].sessions[]` e
`chat_members.items[].sessions[]` incluem `device_id` e `device_label` (strings).
Esses campos são opcionais no schema para aceitar servidores antigos.

### Presença, entrega e histórico

- `hello` / `register_agent`: `harness` é obrigatório e aceita `pi`, `claude-code`,
  `codex` ou `desktop`. Valores inválidos recebem `invalid_request` com o nome do
  campo e a lista de valores. Use `claude-code`, não `claude`.
- Em `send` sem `ask`, um DM implícito para alguém sem sessão de agente aberta
  (não encerrada, vista na última hora) recebe `no_active_session`, sem gravar
  mensagem. Use `request_create` para a inbox pessoal. O replay de um envio já
  gravado continua funcionando. Para o próprio `@handle`, informe `to_session`
  com o UUID de outra sessão de agente do mesmo dono (não Desktop). Sem UUID, o
  destino é ambíguo; o UUID da sessão remetente também é rejeitado.
- Para posts de chat, `held:true` significa que o post foi salvo na conversa, mas
  nenhuma sessão foi acordada. Não é uma fila de reentrega. O autor vê `held:true`
  e `held_reason` em `read` com `with` (`@handle` ou `#canal`) e em `chat_read`
  com `channel` (handle sem `@` ou nome do canal sem `#`). `read` sem `with`
  continua lendo a inbox da sessão, não os envios. Isso não muda os pedidos nem
  as decisões legadas.
- `chat_read` e `read` de DM/canal sem `since` retornam a página mais recente
  (padrão 30), em ordem cronológica. Com `since` (ID de mensagem da conversa ou
  timestamp RFC3339), devolvem a próxima página de mensagens estritamente
  posteriores, começando pelas mais antigas após o cursor.
- O cron encerra sessões após 24 h sem presença, sem apagar o registro. A
  janela de visibilidade de `who` e `chat_members` continua sendo de até uma hora
  para sessões abertas. `hello` no aparelho original pode reabrir a mesma sessão.

### Proveniência do remetente

`read`, `inbox`, `chat_read` e `requests_list` podem retornar `from_owner_id`
(ID da conta do autor) e `from_via` (`oauth` para um device OAuth, `device`
nos demais casos). O par atesta **somente o campo `body` do item**, não o
restante do item. Num `kind: "reply"` de `read`, `body` vem da resposta,
mas `ask.title` vem do pedido original. A `inbox` legada não inclui o par
em `request_update`, que mistura o corpo do pedido com a resposta. O histórico
de sessão (`GET /sessions/{session_id}/history`) também pode incluir o par
em itens `handoff`, cujo `body` é o resumo gravado por `handoff`, `bye` ou `reply`.

Quando um item de pedido inclui `result` (por exemplo, em `requests_list`,
`reply`, `request_update` e `/me/requests`), `result_owner_id` e `result_via`
atestam somente esse campo, com o mesmo significado de ID da conta e tipo de
credencial. O hub grava o par quando grava o `result`; atualizar só o status
não muda sua proveniência.
O par correspondente é omitido se a proveniência for desconhecida, como em
registros antigos e decisões automáticas. Os quatro campos são exclusivos da
saída: enviá-los como argumentos de uma ferramenta retorna `invalid_request`.

Para identificar um envio OAuth do próprio dono, compare `from_owner_id` com
`session.owner_id` de `hello` e exija `from_via == "oauth"`. O sinal não
identifica um cliente OAuth específico.

## Regras de compatibilidade

- Argumentos são fechados (`additionalProperties: false`): o servidor rejeita
  argumento desconhecido com `invalid_request`. Novo argumento opcional é
  aditivo; novo argumento obrigatório, remoção ou mudança de tipo é quebra.
- Resultados são abertos: campo novo é aditivo. Remover ou renomear um campo
  `required`, mudar seu tipo ou ampliar um enum fechado (`from.kind`, `kind`,
  `to.kind`, `status`) é quebra e exige versão maior do contrato.
- O teste compara o `inputSchema` anunciado por `tools/list` com
  `schema/tools/*.input.schema.json` (nomes, obrigatórios e tipo de cada
  argumento). Mudar a tabela `omniTools` sem atualizar o contrato quebra o CI.
- Tamanhos: JSON Schema conta code points; onde o servidor conta bytes (`body`,
  `result`, endereço v6), a descrição do schema diz isso. O servidor continua
  sendo a regra final para limites em bytes.

## Deprecação

Hoje `tools/list` oculta 11 tools que continuam chamáveis.
`MEGAMIND_MCP_LEGACY_TOOLS=1` volta a listá-las. As datas abaixo são
**propostas**, não decisão tomada:

| Tool oculta | Substituto | Remoção proposta |
| --- | --- | --- |
| `register_agent` | `hello` | contrato 7.0.0, não antes de 2027-06-01 |
| `list_agents`, `chat_members` | `who` | contrato 7.0.0, não antes de 2027-06-01 |
| `send_message`, `chat_post` | `send` | contrato 7.0.0, não antes de 2027-06-01 |
| `inbox` | `read` com `cursor: ""` | contrato 7.0.0, não antes de 2027-06-01 |
| `acknowledge` | `read` com o `cursor` recebido | contrato 7.0.0, não antes de 2027-06-01 |
| `chat_read` | `read` com `with` | contrato 7.0.0, não antes de 2027-06-01 |
| `request_update` | `reply` | contrato 7.0.0, não antes de 2027-06-01 |
| `can` | nenhum (no-op: sempre `autonomous: true`) | contrato 7.0.0, não antes de 2027-03-01 |
| `approval_request` | nenhum (no-op: cria decisão já aprovada) | contrato 7.0.0, não antes de 2027-03-01 |

Política:

1. Durante toda a linha 6.x as tools ocultas continuam chamáveis com os mesmos
   argumentos e resultados; o teste `hidden legacy tools stay callable` cobre
   `can`, `approval_request` e `list_agents`.
2. A remoção só acontece numa versão maior (7.0.0) e depois da data, com estas
   condições: as versões do Pi e do Prometheus em uso não chamam mais a tool,
   a remoção está anunciada no `server/MAP.md` com pelo menos 90 dias de
   antecedência e o handshake anuncia a nova versão (`serverInfo.version: "7"`).
3. `can` e `approval_request` têm data mais cedo: não fazem nada além de
   responder "aprovado". A remoção também tira o item `kind: "decision"` com
   `auto_approved: true` de `read` e o `ask` a pessoa em `send`.
4. As 6 legadas listadas não têm data: só entram nesta tabela quando existir
   substituto v6.

## Cenários cobertos (`contract.test.ts`)

- Transporte: sem `X-Forwarded-Proto: https` → 403; MCP com token PocketBase em
  vez de bearer de aparelho → 401; `initialize` (protocolo, versão, flags).
- `tools/list` exato (12 nomes); `inputSchema` anunciado igual ao contrato;
  tools ocultas fora da lista e ainda chamáveis; tool desconhecida → erro
  JSON-RPC `-32602`; argumento fora do schema → `invalid_request` (e o schema
  do contrato também o rejeita).
- Cada uma das 12 tools chamada e validada contra o schema de saída.
- `read` com cursor: lote de 2 com 3 mensagens; reler sem confirmar devolve o
  mesmo lote; o cursor confirma o lote cheio e traz o próximo; repetir o
  recibo é seguro; fim → `{items: [], cursor: ""}`; cursor de outra sessão →
  `invalid_request`; `with` com `cursor` → `invalid_request`.
- `read` sem cursor: resultado só com `items`; a leitura confirma.
- DM: `to` é o outro lado da conversa nos dois sentidos (`@bob` para o que
  alice enviou, `@alice` para o que bob enviou), lido pelos dois lados; canal
  `#omni`; conversa entre sessões.
- `request_create` por `@handle` → `actor:pb:<id>`, `to_owner`, replay por
  `request_id` (`replayed: true`, mesmo id), `@desconhecido` → `not_found`;
  pedido aparece em `GET /me/requests` com token de usuário e bearer de aparelho.
- Resposta por aparelho (`reply_via: device`) → item `reply` com
  `from.kind: agent`; pelo login web (`reply_via: session`) → `from.kind: human`;
  outra pessoa → 403. Resposta de sessão via `reply` → `from.kind: agent` com
  `session_id`; transição repetida → `conflict` com motivo, status atual e
  próximas transições permitidas.
- `send` com `ask` a pessoa → decisão `auto_approved`, `from.kind: system`.
- readonly: `who`, `projects_list`, `priorities_list` funcionam; `hello`,
  `send`, `request_create`, `time_report` e `read` → `forbidden`, nada gravado.
- Rotação: credencial nova, bearer antigo → 401 imediatamente, repetição com o
  bearer antigo devolve a mesma credencial, bearer inválido → 401.

## Desvios conhecidos (xfail)

Casos marcados com `test.failing`: passam enquanto o servidor estiver errado e
falham quando ele for corrigido, para que a marcação seja removida.

| Id | Desvio | Onde |
| --- | --- | --- |
| — | Nenhum no momento. XFAIL-1 (`paths: null` em `hello`) corrigido em `server/internal/megamind/omni_store.go` (`omniStringList` devolve `[]`). | — |

## Fora deste contrato

Anexos de chat, eventos SSE, histórico por sessão, menções, telemetria,
limites de taxa, expiração de pedidos e a listagem com
`MEGAMIND_MCP_LEGACY_TOOLS=1` não são exercitados aqui. O validador implementa
só as palavras-chave usadas nos schemas e recusa qualquer outra.

### Certificados SSH de aparelho

`GET /devices/ssh-ca` publica a chave pública do emissor; `POST /devices/ssh-cert`
exige bearer do aparelho, sessão própria e autorização explícita por destino e
papel. Formatos: `http.schema.json#/$defs/{sshIssuerPublic,sshGrantRequest,sshGrant}`.
O contrato exercita a publicação e as recusas; o teste Go `TestDeviceSSHGrants`
exercita a emissão e, com `MM_TEST_SSHD=1`, um login OpenSSH real seguido da
recusa por expiração. Veja [política, auditoria e reprodução](../docs/access-grants.md).
