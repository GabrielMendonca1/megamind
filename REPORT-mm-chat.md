# Chat da pessoa e espaços

O desktop usa só a API local. Leia `url` e `token` de `<MEGAMIND_HOME>/mm/api.json` (padrão: `~/.config/megamind/mm/api.json`). Use `Authorization: Bearer <token>`, sem `Origin`. Nos POST e DELETE, envie também `Megamind-Account: <id>` da conta que abriu a tela (`GET /v1/status` → `account.id`); nos GET é opcional. O mm usa a credencial do device daquela empresa. Ler ou postar não faz `hello`, não cria agente nem renova presença.

**Contrato local** — prefixo `/v1/companies/{slug}`. Sucesso: HTTP 200, JSON. Na tabela, `P`, `C`, `M` e `S` são os objetos dos exemplos abaixo (IDs abreviados).

| Método e caminho | Corpo | Resposta |
|---|---|---|
| `GET /people` | — | `{"items":[P]}` |
| `GET /conversations` | — | `{"items":[C]}` |
| `GET /conversations/{with}/messages[?since=...]` | — | `{"channel":"dm:u1:u2","items":[M]}` |
| `POST /messages` | `{"to":"@ana"\|"#geral"\|"<canal>"\|"space:s1","body":"Oi","reply_to?":"m1","request_id?":"uuid"}` | `{"message_id":"m2","channel":"space:s1"}` (para DM, `channel` é `dm:...`) |
| `POST /requests` | `{"to":"@ana","project_id":"app","space_id?":"s1","title":"Revisar","body":"Pode ver?","ttl_hours?":24,"request_id?":"uuid"}` | `R` (mesmo formato de `/me/requests`, com `space_id` opcional) |
| `GET /spaces[?project=app]` | — | `{"items":[S]}` |
| `POST /spaces` | `{"project":"app","name":"Revisão","branch":"main"}` | `{"id":"s1"}` |
| `GET /spaces/{id}` | — | `S` |
| `POST /spaces/{id}/join` | — | `{"id":"s1"}` |
| `POST /spaces/{id}/leave` | — | `{"id":"s1"}` |
| `DELETE /spaces/{id}` | — | `{"id":"s1"}` |

**P** (sem handle endereçável: `handle:""`; `agents` exclui o desktop e sessões `hidden` de terceiros):
```json
{"id":"u2","handle":"ana","name":"Ana","online":true,"app_online":true,"agents":[{"session_id":"uuid","project":"app","branch":"main","label":"Testes","note":"rodando suíte","state":"working","busy":true,"last_seen":"2026-01-02T12:01:00Z"}]}
```
**C** (`kind`: `dm`, `group` ou `space`; sem mensagem: `last_message:null`, `last_message_at:""`):
```json
{"channel":"dm:u1:u2","kind":"dm","handle":"ana","name":"Ana","last_message_at":"2026-01-02T12:00:00Z","last_message":{"id":"m1","author_kind":"human","author_name":"ana","author_label":"","author_session":"","body":"Oi","body_placeholder":false,"created_at":"2026-01-02T12:00:00Z"}}
```
**M** (`author_kind`: `human` ou `agent`; em DMs, pedidos entre o par são fundidos em ordem cronológica com `kind:"ask"` e `ask:{id,title,status,project_id,result,space_id?}`):
```json
{"id":"m1","author_id":"u2","author_name":"ana","author_kind":"human","body":"Oi","reply_to":"","created_at":"2026-01-02T12:00:00Z"}
```
Use o `channel` recebido como `{with}`, `@handle` para DM ou `#geral` para o canal geral. Sem `since`, vêm as 30 últimas em ordem cronológica; com o ID da última lida (mensagem ou ask em DM, ou data RFC3339), vêm até 30 posteriores. `reply_to` deve pertencer à mesma conversa. Texto até 8 KiB, com bloqueio server-side de credenciais/segredos (`secret_detected`). Este contrato não envia arquivos.

**S** (o dono já entra como membro; `owner` é o ID da pessoa no hub; `members[].role` é `"owner"` ou `"member"`, e `agents` filtra sessões do projeto compatíveis com a `branch` do space):
```json
{"id":"s1","company":"lumen","project_id":"app","name":"Revisão","branch":"main","owner":"u2","visibility":"shared","created_at":"2026-01-02T12:01:00Z","members":[{"id":"u2","handle":"ana","role":"owner","agents":[{"session_id":"uuid","project":"app","branch":"main","label":"Testes","note":"rodando suíte","state":"working","busy":true,"last_seen":"2026-01-02T12:01:00Z"}]}]}
```
O catálogo precisa ter o projeto compartilhado e visível. A empresa vê espaço, membros e atividade; só membros veem as prévias e podem ler/postar. Só o dono apaga (inclusive as mensagens); ele não pode sair sem apagar. Conta `readonly` não altera nada. `agents:[]` significa sem agentes públicos vivos naquela branch/projeto; `idle` tem `busy:false`.

**Pedidos e resposta em 1 passo.** `POST /requests` cria um pedido rastreado para o ator destinatário (inclusive para o próprio usuário) sem exigir sessão viva; dispara `inbox_open` no `mm` do destinatário e aparece em `/me/requests?box=outbox` (com `space_id` quando informado). Em `POST /hub/{slug}/me/requests/{id}/reply`, responder com `{"status":"done","result":"..."}` (com `result` não vazio) fecha um pedido `sent` em um passo sem acordar agente; `{"status":"done"}` sem `result` continua retornando `409`.

**Eventos e versões.** `GET /v1/events` emite `event: chat`, `data: {"company":"lumen","account":"acc_..."}`. É aviso, não histórico: releia com `since`, também ao reconectar e periodicamente se o stream cair. `GET /v1/status` anuncia `chat_person_v1`, `spaces_v1` e `person_requests_v1` em `features` (suporte **local** do `mm`). Toda resposta do hub em `/person` devolve o header `Megamind-Person-Features` (repassado pelo `mm`) com as capacidades ativas naquele hub (`group_post,people_presence,space_branch_agents,person_requests,dm_asks,one_step_reply`). Hub antigo: `501 {"error":"unsupported_feature","message":"update the company hub for person chat and shared spaces"}`. Outros erros: `{"error":"código","message":"explicação opcional"}`; `account_changed` (409) exige atualizar a tela, não repetir com outra identidade.

**Para ativar:** atualizar o mm e fazer deploy do hub em cada empresa. No hub, as mesmas rotas ficam em `{api_prefix}/person`; a migração cria `mm_spaces` e a relação opcional em `mm_chat_messages`. O stream de device só inclui o novo aviso com opt-in. Não há mudança obrigatória nos clientes antigos.

**Teste local, sem credenciais reais:** na raiz, `MM_E2E_CHAT_ONLY=1 bash e2e/directory/mm.sh` sobe control, dois hubs TLS e um mm com raiz temporária e cofre em arquivo, testa espaço/envio/prévia/cursor/SSE e encerra. Requer Go 1.26.3, Python 3 e OpenSSL 3+. Testes Go: `(cd node && GOTOOLCHAIN=go1.26.3 go test ./...)`; com o site compilado em `server/internal/site/dist`, `(cd server && GOTOOLCHAIN=go1.26.3 go test -tags testing -timeout 25m ./internal/megamind ./internal/migrations)`.
