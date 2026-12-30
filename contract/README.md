# Contrato Megamind MCP/HTTP

O contrato entre o servidor (`server/`) e o `mm` (`node/`):
um catálogo único de tools MCP e os testes que sobem o servidor real num
diretório temporário, sem mocks.

| Item | Valor |
| --- | --- |
| Versão do contrato | `8.0.0` (`manifest.json`) |
| Catálogo de tools | `mcp-tools.json`: nomes, descrições, schemas planos e estritos, anotações, quem serve cada tool (`local`, `company`), toolsets e a flag de Spaces |
| Credentials in session text | `session-text.json`: made-up texts that mm and the server must each clean (`internal/redact`, the same file in both modules), and what cannot be recognised (`lost`) |
| Cópias do catálogo | `node/internal/mcp/catalog.json` e `server/internal/megamind/mcp_catalog.json`, gravadas por `sync.sh`; os testes de cada módulo falham se a cópia diferir |
| Protocolo MCP | JSON-RPC por `POST /api/<tenant>/mcp`, sem estado; a sessão do chamador vai em `_meta["megamind/session_id"]` |
| Nomes antigos | só em `tools/call`, pela tabela de aliases do hub; contagem em `/api/<slug>/health` (`mcp_aliases`) |

Depois de editar `mcp-tools.json`, rode `contract/sync.sh`.

## Layout

```text
contract/
  mcp-tools.json           o catálogo único de tools MCP
  sync.sh                  copia o catálogo para node e server
  manifest.json            versão, tools de runtime e nomes antigos aceitos
  schema/
    common.schema.json     ids, endereços, limites, RequestItem
    error.schema.json      {"error":{code,message,detail?}} (HTTP e isError do MCP)
    read.schema.json       envelopes de read: items, cursor, item, from.kind
    http.schema.json       initialize, tools/list, tools/call, matrícula, rotação, /me/requests
    tools/projects_list.output.schema.json  resposta da rota HTTP /projects
  tests/
    validator.ts           validador JSON Schema (subconjunto 2020-12), sem dependências
    hub.ts                 sobe o servidor e provisiona empresa, pessoas e aparelhos
    schemas.test.ts        checagem estática dos schemas
    contract.test.ts       cenários contra o servidor real
  run.sh                   build do servidor + bun test
```

## Rodar

```bash
bash contract/run.sh                                  # compila server/ e testa
MEGAMIND_CONTRACT_BIN=/caminho/megamind bash contract/run.sh   # reusa um binário
CONTRACT_KEEP_DIR=1 bash contract/run.sh              # mantém dados e hub.log
```

Requer Go (`GOTOOLCHAIN` padrão `go1.26.3`) e bun (só como executor dos
testes). Os testes não acessam a rede: o servidor recebe um ambiente limpo (sem token GitHub,
catálogo `projects.json` local) e escuta só em `127.0.0.1`.

O provisionamento é o de uma equipe: o operador cria a empresa e imprime links
de entrada pela linha de comando; o dono convida; cada pessoa entra, aceita e
aprova seus aparelhos no navegador; cada aparelho escolhe o bearer, inicia a
matrícula com o hash e faz poll. O servidor exige TLS: roda com
`MEGAMIND_TRUSTED_PROXY_CIDRS=127.0.0.1/32` e os testes enviam
`X-Forwarded-Proto: https`, como o proxy faz. O papel somente leitura e a
expiração de uma concessão são escritos no banco, como `megamind admin` faria.

## Tools

A árvore aprovada (leitura com `readOnlyHint: true`, escrita com `false`;
`destructiveHint: true` só em `stop_session`):

| Grupo | Tools |
| --- | --- |
| Leitura | `get_status`, `list_sessions`, `read_session`, `read_inbox`, `wait_for`, `search_workspace`, `list_projects`, `read_board` |
| Escrita | `send_message`, `reply_request`, `delegate_task`, `start_session`, `steer_session`, `stop_session`, `claim_area`, `release_area`, `post_note` |
| Só para agentes pessoais (`attach`) | `attachment_upload` (e `attachment_ids` em `send_message`) |
| Com Spaces ligado | `list_spaces`, `read_space`, `set_space_work` |
| Runtime (nunca listadas) | `hello`, `bye`, `time_report`, `command_result`, `attachment_upload`; e as da hive, que só o `mm` oferece à sessão dela: `hive_look`, `hive_steer`, `hive_land`, `hive_check`, `hive_settle` |

O `mm` serve todas (as locais funcionam sem empresa conectada); o hub serve as
de `serves: company`, sem as props só do `mm` (`company`, `where`), filtradas
por papel, permissão de controle e Spaces. Argumentos desconhecidos ou de tipo
errado falham antes de qualquer leitura ou escrita, nomeando a chave. Respostas
a modelos vêm sem nulos, vazios e campos internos, limitadas a 16 mil
caracteres com aviso de corte; `X-Megamind-Format: full` devolve o payload
inteiro (o `mm` e os runtimes usam).

## Nomes antigos

`manifest.json` (`aliases`) lista os nomes de superfícies anteriores (v6, v8 e
os legados) que o hub ainda aceita em `tools/call`, levados às tools novas.
Nunca aparecem em `tools/list`. Cada chamada conta em `/api/<slug>/health`
(`mcp_aliases.names.<nome>.hits`, com `since` e `last`); um nome com zero
chamadas por 7 dias sai da tabela.

## Cenários cobertos

- `contract.test.ts`: transporte (TLS, 401, skills), `initialize` com
  instruções, catálogo igual ao `tools/list`, readonly, validação antes de
  gravar, aliases contados, mensagens com recibo por cursor, pedido respondido
  em uma chamada, delegação por `@handle`, board e claims, rotação de credencial.
- `operator.test.ts`: consentimento humano para controle de sessão, comandos
  presos ao dono e ao aparelho, `start_session` com worktree, anexos de clientes
  antigos pela tabela de aliases.
- `schemas.test.ts`: o catálogo (schemas planos e estritos, props tipadas,
  descrições curtas, anotações completas, orçamento de tamanho) e os schemas HTTP.

## Desvios conhecidos (xfail)

Casos marcados com `test.failing`: passam enquanto o servidor estiver errado e
falham quando ele for corrigido, para que a marcação seja removida.

| Id | Desvio | Onde |
| --- | --- | --- |
| — | Nenhum no momento. XFAIL-1 (`paths: null` em `hello`) corrigido em `server/internal/megamind/omni_store.go` (`omniStringList` devolve `[]`). | — |

## Fora deste contrato

Anexos de chat, eventos SSE, histórico por sessão, menções, telemetria,
limites de taxa e expiração de pedidos não são exercitados aqui. O validador implementa
só as palavras-chave usadas nos schemas e recusa qualquer outra.

### Certificados SSH de aparelho

`GET /devices/ssh-ca` publica a chave pública do emissor; `POST /devices/ssh-cert`
exige bearer do aparelho, sessão própria e autorização explícita por destino e
papel. Formatos: `http.schema.json#/$defs/{sshIssuerPublic,sshGrantRequest,sshGrant}`.
O contrato exercita a publicação e as recusas; o teste Go `TestDeviceSSHGrants`
exercita a emissão e, com `MM_TEST_SSHD=1`, um login OpenSSH real seguido da
recusa por expiração. Veja [política, auditoria e reprodução](../docs/access-grants.md).
