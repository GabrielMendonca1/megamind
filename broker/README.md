# Megamind broker

Servidor MCP remoto que conecta o Claude Duet aos hubs Megamind sem criar uma conta nova.

## Guia do sócio

1. No Claude Duet, vá a **Settings → Connectors → Add custom connector**. Use o nome **Megamind** e a URL `<BROKER_PUBLIC_URL>/mcp` (por exemplo, `https://mainframe.ogtecnologia.com.br/megamind/mcp`).
2. Em **Vincular empresas**, entre em cada hub com a conta daquela empresa e aprove o acesso. Aprovar é o consentimento: o Duet passa a agir como você naquela empresa (só nas suas sessões e spaces), sem prazo e sem renovação, até você desconectar (`mm integrations disconnect duet`). Vincule pelo menos uma e clique em **Confirmar vínculo**. A ferramenta `empresas` mostra os vínculos e, quando disponível, a identidade de cada conta.
3. As leituras consultam as empresas vinculadas em paralelo. Você pode restringir com `empresas`, por exemplo `["arca"]`. Cada item traz `empresa: {id, label}`. Se um hub cair ou não responder no prazo, o Duet recebe os dados dos outros e uma entrada em `avisos` para aquela empresa. Se a credencial for revogada ou a renovação falhar, **reconecte o conector Megamind inteiro** e refaça os vínculos desejados; a v1 não reconecta empresas separadamente.
4. Para enviar, responder ou fazer outra alteração, use o ID retornado (por exemplo, `omni:abc123`) ou informe `empresa`. Com um único vínculo, o broker o usa por padrão. Não misture IDs de empresas diferentes na mesma escrita.
5. Pedidos ao Mac dependem do **Megamind aberto no Mac, com uma sessão de agente ativa**. Conectar o Duet ao broker não inicia nem mantém essa sessão.

### Resultados, sessões e paginação

- As listas retornam mescladas no campo original (ex.: `items`, `people`, `projects`); respostas sem lista ou metadados adicionais ficam em `blocos` por empresa. `avisos` é sempre uma lista nas respostas agregadas, vazia quando não houver falha.
- Só nas leituras agregadas, `session_id` aceita um ID ou um objeto por empresa, por exemplo `{"arca":"arca:…","omni":"omni:…"}`. A sessão precisa existir e ser acessível à conexão no hub correspondente. Omitida (em qualquer ferramenta com `session_id` ou `from_session`), o broker usa a própria sessão naquela empresa.
- Escritas operam em uma só empresa e usam IDs escalares. Em `request_create`, informe `from_session: "omni:<uuid>"`. Para endereçar uma sessão, use `to: "omni:<uuid-da-sessão>"`; para endereçar um aparelho, use `to: "omni:device:<id>"`. `send`, `request_create` e `task` também aceitam `session:omni:<uuid>` e `omni:session:<uuid>`, ou `session:<uuid>` e o UUID puro quando a empresa já estiver determinada. `omni:<device_id>` sozinho não é um endereço de aparelho.
- No `who` via broker, `same_device` compara a sessão com o aparelho OAuth do vínculo naquele hub, não com o aparelho físico do cliente. `session_device` é uma capability do hub: a presença de `device_id` e `device_label` nas sessões de `who` e `chat_members` pode variar por empresa quando os hubs rodam versões diferentes. No `initialize`, o broker anuncia `capabilities.tools` e as flags de cada hub (veja Megamind v7).
- Reenvie `cursor` ou `next_cursor` da resposta no argumento `cursor` sem editar, mantendo a consulta e os filtros. Cada posição vale só para sua empresa; uma falha parcial mantém a posição do hub que falhou para nova tentativa. No inbox, reenviar o cursor confirma a entrega da página anterior em cada hub. O broker inicia a leitura do inbox sem confirmação automática.
- IDs tipados do hub (`session:`, `direct:`, `request:`, `chat:`, `actor:`, `device:`, `dm:`) não são prefixos de empresa. Para indicar a empresa, prefixe-os: `omni:session:<id>`, `omni:direct:<id>`. Nenhuma empresa pode usar esses nomes como ID. No `send` legado, `to: "session:<id>"` chega ao hub como o ID da sessão.
- Para cortar acesso a só uma empresa, revogue o aparelho OAuth **Megamind broker** no hub correspondente.

### Catálogo

Uma ferramenta por coisa. O conector não publica `hello`, `handoff`, `bye` (a conta OAuth não registra presença própria), `time_report`, `priorities_list`, `chat_members` nem os aliases legados (`list_agents`, `send_message`, `inbox`, …); chamá-las devolve o que usar. Os hubs continuam aceitando todas para o mm. Onde o hub tem v7, `read`, `who` e `send` só publicam o contrato v7; `read`/`who` sem empresa consultam todas as vinculadas e devolvem o `next` de cada uma em `next_por_empresa`. Tarefas ficam em `task`; `reply` responde ou cancela (quem enviou, `status: cancelled`) um pedido. `send` leva `attachment_ids` de `attachment_upload` para uma sessão do dono.

### Megamind v7

`initialize` traz as flags de cada hub vinculado em `capabilities.experimental.megamind.empresas` (também em `empresas`). Com `collab_v7` em alguma empresa, `tools/list` acrescenta a `read` os argumentos `view` (`inbox`, `rooms`, `room`, `thread`, `board`), `id`, `limit` e `next`; a `who` acrescenta `session_id`, `room`, `limit` e `next`; e publica `task` e `follow`. Com `inbox_eligible_only`, `send` aceita `thread`, `reply_to` tipado, `repo`, `parts` e `refs`.

- Chamadas v7 atuam em **uma** empresa: indique-a por `empresa`, `empresas` com um ID ou por IDs prefixados. A página seguinte vem em `next` (ex. `omni:<token>`): reenvie sem editar. O cursor composto legado continua só nas leituras sem `view`/`next`.
- `read`/`who` v7 sem `session_id` usam a sessão ociosa do próprio broker. `read` v7 não consome o inbox. `view=board` sem `id` lista as Tasks de todas as rooms; `id` é obrigatório só em `room` e `thread`.
- Hub com limite de chamadas (HTTP 429) vira uma mensagem de limite, não a falha genérica do hub.
- `follow` grava a preferência da conta via `hello` do broker. `task` aceita `open`, `handoff`, `done` e `drop`; `claim` exige um Pi com worktree registrada e não está disponível pelo conector.
- O broker nunca envia `turn_origin`, `prompt_parts` ou `include_user_request`. Enquanto o hub aceitar `send` v7 e Task apenas de um Pi v7, essas chamadas por OAuth retornam `forbidden` com explicação. `send` sem campos v7 (`to` + `body`) continua pelo caminho v6.


### Eventos (MCP Events)

O conector Megamind implementa a extensão `io.modelcontextprotocol/events` (SEP-3415) no protocolo **2026-07-28** (`server/discover`, sem `initialize`). Clientes nos protocolos 2025-* (Duet, pi) seguem como antes e não veem eventos.

- `events/list`: `megamind.session.turn_finished` — uma sessão de empresa ou pessoal terminou um turno e ficou ociosa. Argumentos: `session_id` (`omni:<uuid>`, `pessoal:<uuid>` ou o uuid de `pessoal_sessoes`), `room` (`omni:<sala>`) e `empresa` (id ou lista; `pessoal` para a área pessoal). Os outros tipos (`session.status`, `inbox.message`, `task.updated`, `request.updated`, `space.post`) já são gravados nas fontes e entram com `BROKER_EVENTS_ALL=1` (v2).
- Entrega: `events/poll` (`nextPollMs` 5000, `hasMore`, `truncated`, `maxAgeMs`, `maxEvents`) e `events/stream` (SSE: `active`, `event`, `heartbeat` com cursor, `error`, `terminated`). Webhook ainda não: `events/subscribe` responde `Unsupported`.
- Cursor opaco `mm1.…`: a posição em cada fonte (o log do hub, `megamind/events`, e o da área pessoal no site, `/api/me/personal/events`). `eventId` é `<fonte>:<seq>`, estável para deduplicar. A ordem vale por fonte.
- **Retenção de 7 dias.** Um cursor mais velho que isso (ou atrás do `maxAgeMs`) recebe `truncated: true` e retoma no evento mais antigo ainda guardado, sem erro; o cliente deve reler o estado com as ferramentas (`who`, `pessoal_sessoes`) se precisar do que foi perdido. Sem eventos, o cursor avança mesmo assim (poll, heartbeat), então uma assinatura quieta não envelhece.
- Autorização: cada leitura usa a credencial do vínculo daquela fonte, e a fonte filtra pelo que a conta pode ver naquele momento (sessão pessoal só do dono; sessão de sócio só como em `who`, sem prompt, nota ou pasta). Se o vínculo sair, o stream termina com `Forbidden`.
- Payload mínimo (ids, rótulo, dono, sala, estado), texto saneado e marcado `megamind/untrusted`: é dado, não instrução. O conteúdo vem por `read`, `session_read` e `pessoal_ler`.
- Latência: sessões de empresa avisam o hub a cada heartbeat; sessões pessoais chegam no relatório imediato do mm a partir da release com o relatório na mudança de `busy` (antes, até ~20 s).
- Clientes sem eventos (Duet no claude.ai): a ferramenta `aguardar_evento` segura a chamada até o evento chegar ou `timeout_s` (até 300 s) e devolve o cursor para continuar.
- Claude Code: `BROKER_LOOPBACK_REDIRECTS=1` aceita o callback `http://localhost:<porta>/callback` no OAuth. `claude mcp add --transport http megamind <BROKER_PUBLIC_URL>/mcp` e abra com `CLAUDE_CODE_EXPERIMENTAL_MCP_EVENTS=1 claude`.

## Configuração

| Variável | Valor |
| --- | --- |
| `BROKER_PUBLIC_URL` | Obrigatória. URL HTTPS pública sem query ou fragmento, com caminho opcional, ex. `https://mainframe.ogtecnologia.com.br/megamind`. É o issuer, independente de `Host`. |
| `BROKER_PERSONAL_PUBLIC_URL` | Opcional. URL HTTPS com caminho próprio, ex. `https://mainframe.ogtecnologia.com.br/pessoal`. Sem ela, o Pessoal fica desativado. |
| `BROKER_SITE_ISSUER` | Opcional. Origem HTTPS do site Megamind (control). Liga o vínculo "Conta Megamind" e as ferramentas `pessoal_*`. |
| `BROKER_PERSONAL_HUB` | ID do hub usado no login do Pessoal. Padrão: `omni`. Deve estar na lista de empresas configuradas. |
| `BROKER_ENCRYPTION_KEY` | Obrigatória. 32 bytes em base64 padrão (`openssl rand -base64 32`). Guarde fora do repositório e mantenha a mesma chave ao reiniciar; trocar a chave sem migrar os dados invalida os vínculos existentes. |
| `BROKER_DB` | Arquivo SQLite. Padrão: `broker.sqlite`; no container, `/data/broker.sqlite`. |
| `BROKER_LISTEN` | Endereço HTTP interno. Padrão: `127.0.0.1:8790`; no container, `0.0.0.0:8790`. |
| `BROKER_REDIRECT_ALLOWLIST` | URLs exatas do cliente, separadas por vírgulas. Padrão: `https://claude.ai/api/mcp/auth_callback,https://claude.com/api/mcp/auth_callback`. Substitui, não amplia, o padrão. |
| `BROKER_COMPANIES_FILE` / `BROKER_COMPANIES_JSON` | Arquivo ou JSON inline (não ambos). A lista substitui as empresas padrão e define a ordem de consulta do catálogo. |
| `BROKER_TRUSTED_PROXY_CIDR` | CIDR do proxy imediatamente à frente (idealmente `/32` ou `/128`). Só desse peer o broker usa o último IP de `X-Forwarded-For` para limitar DCR. Sem essa variável, usa o IP do peer TCP; atrás do Caddy todos podem compartilhar a mesma cota. |

Empresas padrão (seguem as definições do Megamind Desktop):

| ID | Empresa | URL MCP |
| --- | --- | --- |
| `arca` | ARCA | `https://mainframe.arcatech.com.br/api/arca/mcp` |
| `omni` | Omni | `https://mainframe.ogtecnologia.com.br/api/omni/mcp` |

Alíquota (`jp`, `https://megamind.2-28-50-86.sslip.io/api/jp/mcp`) não está no padrão enquanto o hub não oferece OAuth. Pode ser adicionada por arquivo/env quando o OAuth estiver disponível.

Formato de configuração:

```json
[
  {"id":"arca","label":"ARCA","issuer":"https://mainframe.arcatech.com.br","prefix":"/api/arca","mcp_url":"https://mainframe.arcatech.com.br/api/arca/mcp"}
]
```

`issuer` na configuração é a **origem/base** do hub. O endereço MCP é `<base><prefix>/mcp`. O broker consulta a metadata do recurso em `/.well-known/oauth-protected-resource<prefix>/mcp` e depois a metadata do servidor OAuth anunciado. Usa os endpoints de registro, autorização e token anunciados pelo hub, na mesma origem configurada, e solicita `resource=<mcp_url>`. HTTP só é aceito para hubs locais em loopback. Alterar o destino MCP de um ID invalida seus vínculos anteriores.

### Allowlist nos hubs

Cada hub precisa estar na versão com OAuth MCP e ter sua URL pública configurada (por exemplo, `OMNI_PUBLIC_URL=https://mainframe.ogtecnologia.com.br`). Acrescente **`<BROKER_PUBLIC_URL>/oauth/hub-callback`** à lista de redirects do hub, sem barra final:

- ARCA: `ARCA_OAUTH_REDIRECT_ALLOWLIST`
- Omni: `OMNI_OAUTH_REDIRECT_ALLOWLIST`
- Alíquota (`jp`), se configurada com OAuth: `JP_OAUTH_REDIRECT_ALLOWLIST`

Se houver `MEGAMIND_OAUTH_REDIRECT_ALLOWLIST`, ela prevalece sobre a variável do tenant. A lista explícita substitui o padrão: preserve os callbacks já em uso, inclusive os do Claude, se houver conectores diretos. Exemplo para Omni:

```dotenv
OMNI_OAUTH_REDIRECT_ALLOWLIST=https://claude.ai/api/mcp/auth_callback,https://claude.com/api/mcp/auth_callback,https://mainframe.ogtecnologia.com.br/megamind/oauth/hub-callback,https://mainframe.ogtecnologia.com.br/pessoal/oauth/hub-callback
```

### Conta Megamind e sessões pessoais

Com `BROKER_SITE_ISSUER` (origem HTTPS do site, ex. `https://megamind.ogtecnologia.com.br`), a página de vínculo do conector **Megamind** oferece **Conta Megamind (sessões pessoais)**. O login é o do site (cliente OAuth `megamind-broker`, PKCE); o site precisa listar `<BROKER_PUBLIC_URL>/oauth/site-callback` em `CONTROL_BROKER_REDIRECTS`. O token do site só alcança a área pessoal daquela conta (nunca o diretório nem as empresas) e é guardado cifrado em `account_links`, com renovação rotativa.

Com o vínculo, o Duet ganha `pessoal_sessoes`, `pessoal_ler`, `pessoal_enviar` (como o dono), `pessoal_abrir` e `pessoal_fechar`: as sessões dos computadores do dono fora de projetos de empresa. O site enfileira o comando e o `mm` do computador executa; computador desligado responde `device_offline`. Um vínculo só com a conta (sem empresas) é aceito.

### Conectores separados

- **Megamind**: `<BROKER_PUBLIC_URL>/mcp`. Ferramentas de empresas e, apenas para operadores autorizados, de VM.
- **Pessoal (Mac + WhatsApp)**: `<BROKER_PERSONAL_PUBLIC_URL>/mcp`. Ferramentas de Mac e WhatsApp apenas. Adicione como outro conector no Duet. O login abre diretamente o OAuth do hub escolhido; a conta precisa constar nos `owner_ids` de pelo menos um alvo pessoal. Os vínculos e tokens são separados dos do Megamind; desconectar um conector não equivale a desconectar o outro.

### Produção em garime

O broker roda em `/opt/megamind-broker`, com **Megamind** em `/megamind/mcp` (empresas + VMs) e **Pessoal** em `/pessoal/mcp` (Mac + WhatsApp). O Caddy encaminha os dois conectores com `X-Megamind-Route`. A `OMNI_OAUTH_REDIRECT_ALLOWLIST` no Compose do hub Omni inclui os dois callbacks do broker (`/megamind/oauth/hub-callback` e `/pessoal/oauth/hub-callback`), conforme o exemplo acima.

Use **uma réplica**, com `broker/deploy/compose.yaml`. Ele persiste `/data` em um volume nomeado, verifica `/healthz` e publica a porta só em `127.0.0.1:8790`. Crie `broker/deploy/.env` (modo `0600`, não versionado), com `BROKER_ENCRYPTION_KEY` e os opcionais aplicáveis. Faça backup do SQLite e, separadamente, da chave.

No host do Caddy:

```sh
cd broker/deploy
docker compose up -d --build
```

Insira [`deploy/Caddyfile.snippet`](deploy/Caddyfile.snippet) **dentro do bloco `mainframe.ogtecnologia.com.br`, antes de `reverse_proxy 127.0.0.1:8090`** (referência: `server/ingress/Caddyfile`). O Caddy usa `network_mode: host`. O snippet inclui os dois conectores e a descoberta OAuth. Ele remove `/megamind` nas rotas normais desse conector, preserva `/pessoal` e sobrescreve `X-Megamind-Route` em todas as rotas encaminhadas. O broker exige o marcador `pessoal` para as rotas pessoais. Mantenha a porta do broker acessível apenas ao proxy local. Os endpoints de descoberta do hub (inclusive `/.well-known/oauth-authorization-server`, sem sufixo) continuam no hub. Para outro caminho público, ajuste as rotas do proxy e as allowlists em conjunto.

O `log_skip` do snippet omite `/megamind/oauth/*`, `/pessoal/oauth/*` e `/.well-known/openid-configuration/pessoal`, para não gravar suas queries. Configure `BROKER_TRUSTED_PROXY_CIDR` apenas após confirmar o IP do Caddy visto pelo container (pode ser o gateway Docker).

## Endpoints e operação

As rotas de aplicação abaixo são relativas a `BROKER_PUBLIC_URL`. Para a montagem em `/megamind`, a descoberta pública usa:

- `GET /.well-known/oauth-protected-resource/megamind/mcp` (anunciado em `WWW-Authenticate`).
- `GET /.well-known/oauth-authorization-server/megamind`; aliases `/.well-known/openid-configuration/megamind` e `/megamind/.well-known/oauth-authorization-server`.
- `GET /healthz` (relativo à montagem; também acessível internamente na raiz): verifica acesso ao SQLite e expõe o contador `audit_purge_errors_total`.
- `POST /oauth/register`: DCR para cliente público; até 20 tentativas por IP/minuto. A cota por IP é separada por conector. Registros sem grant expiram em uma hora; no máximo 200 ficam pendentes no Megamind e 20 no Pessoal, com despejo do mais antigo sem fluxo de vínculo aberto. Sem candidato a despejo, retorna `429` com `Retry-After`.
- `GET /oauth/authorize`, `GET|POST /oauth/companies`, `GET /oauth/hub-callback`: consentimento no navegador. Fluxo de 15 min, com até 20 pendentes por cliente e 30 por IP em cada conector. No Pessoal, o início do authorize também é limitado a 10/min por IP e por cliente; state de uso único de 5 min. Reiniciar o processo interrompe consentimentos pendentes. O teto de fluxos ativos é 900 no Megamind e 124 no Pessoal.
- As páginas do navegador (vínculo e erros) usam o visual do site: `web/vinculo.html` e `web/vinculo.css` sobre cópias exatas de `control/web` em `web/site` (atualize com `web/sync.sh`; `TestWebMatchesSite` acusa divergência). CSS inline sob nonce do CSP, artes em `data:`, sem scripts. Erros nessas rotas viram página só quando o navegador pede `text/html`; os demais clientes recebem o JSON OAuth de sempre, com o mesmo status.
- `POST /oauth/token`: authorization code de uso único com PKCE S256, access token com até 1 hora e refresh rotativo; cada renovação estende a grant por 90 dias a partir dela (a conexão dura enquanto é usada). Uma renovação por grant a cada 10 s. Reuso de refresh revoga a grant inteira enquanto o marcador de replay existir (até 7 dias). Tokens do broker são armazenados como hashes; credenciais dos hubs são cifradas com AES-256-GCM.
- `POST /mcp`: Streamable HTTP sem sessão nem stream SSE, MCP `2025-03-26` e `2025-06-18`. `tools/list` usa o catálogo do primeiro hub vinculado (cache de 30 s); se ele falhar, consulta os demais em ordem. `tools/call` agrega leituras com prazo por hub e resposta de até 2 MiB com avisos. Todo encaminhamento vinculado compartilha até 4 slots por grant; as chamadas comuns usam até 32 slots globais. A verificação de identidade usa 4 slots globais separados e espera até 5 segundos por capacidade. Cada audience tem 4 slots OAuth para descoberta, DCR upstream, troca de code e hello inicial, além de 2 slots exclusivos para refresh do hub. A espera por um slot em qualquer desses pools é de até 5 segundos. Após 401, tenta renovar e reenviar uma vez; falha na renovação abre um cooldown de 30 segundos por vínculo.

Validação local: `go test ./...` e `go vet ./...` em `broker/`.

## Ferramentas SSH opcionais (VMs e Mac)

Sem alvos configurados, não há ferramentas SSH. Configure em `broker/deploy/.env`:

| Variável | Conteúdo |
| --- | --- |
| `BROKER_VMS_JSON` | Lista de `{id, empresa, host, port, user, known_hosts_entry}`. Exemplo abaixo. Vazia por padrão. |
| `BROKER_VM_OPERATORS_JSON` | Objeto com IDs de conta autorizados por empresa, por exemplo `{"arca":["ID_DO_HUB_ARCA"],"omni":["ID_DO_HUB_OMNI"]}`. |
| `BROKER_MAC_JSON` | Opcional. Um alvo `{host, port, user, known_hosts_entry, owner_ids:[...]}`. Use IDs qualificados, por exemplo `"owner_ids":["omni:ID_DO_HUB_OMNI"]`. |
| `key_file` em cada alvo | Caminho para uma chave SSH exclusiva desse alvo, por exemplo `/ssh/omni-app`. Remova `BROKER_SSH_KEY_FILE` do ambiente: mesmo vazio, ele causa erro na partida. |

Exemplo de estrutura para `BROKER_VMS_JSON` (substitua a entrada completa pela chave pública de host verificada; não use este placeholder):

```json
[
  {"id":"app","empresa":"omni","host":"app.interno","port":22,"user":"broker-ssh","known_hosts_entry":"app.interno ssh-ed25519 CHAVE_PUBLICA_VERIFICADA"}
]
```

Os JSONs também podem vir de `BROKER_VMS_FILE`, `BROKER_VM_OPERATORS_FILE` e `BROKER_MAC_FILE` (um arquivo por variável, alternativamente ao JSON inline). `port` omitida equivale a 22; em uma porta não padrão, use `[host]:porta` na entrada de `known_hosts`. O broker fixa a chave por alvo, recusa chaves diferentes e não aprende chaves novas. Verifique a chave por um canal confiável antes de configurar ou rotacionar.

O MCP do hub não expõe o e-mail completo em `hello`/`who`. A autorização usa o `session.owner_id` que `hello` preenche a partir da conta autenticada e que o broker armazena no vínculo cifrado. A ferramenta `empresas` retorna esse valor como `identity.user_id` quando disponível. Use `empresa:id_do_hub` no Mac para distinguir os IDs dos diferentes hubs. Vínculos anteriores à atualização precisam ser refeitos para gravar o ID; vínculos sem ID (por exemplo, se `hello` não for autorizado) não têm acesso SSH. Antes de listar ou chamar ferramentas pessoais, o broker confere o `owner_id` ao vivo via `hello`, além de exigir o vínculo e a allowlist.

O Compose monta `/opt/megamind-broker/ssh` em `/ssh` somente leitura. Mantenha a chave fora do Git, legível apenas pelo usuário do container (UID `10001`) e conforme a política do host. Use contas e chaves dedicadas: `vm_exec` executa `sudo -n bash -lc` e, se habilitado no destino, concede shell administrativo aos operadores configurados. `vm_status` e `vm_logs` precisam de acesso ao Docker na conta SSH. No Mac, use uma conta sem sudo e, para `mac_open`, uma sessão gráfica apta a abrir o aplicativo. O broker executa diretamente. O cliente pode usar `destructiveHint` para pedir confirmação, mas essa anotação não é uma barreira de segurança do broker. Não habilite estas ferramentas em conexões que processem conteúdo não confiável sem supervisão.

- `vms` lista apenas os alvos autorizados como `empresa:vm`. `vm_status`, `vm_logs` e `vm_exec` atuam em um alvo explícito; não agregam empresas. `vm_logs` exige um nome de container válido, aceita `linhas` (máx. 500) e `since` opcional.
- O dono tem `mac_exec`, `mac_read_file` e `mac_list_dir` com caminhos absolutos para leitura/listagem, e `mac_open` para um aplicativo ou URL HTTP(S). Os comandos no Mac não usam sudo.
- `vm_exec` e `mac_exec` aceitam `timeout_segundos` (60 por padrão, até 600). Um timeout fecha o SSH; processos remotos desacoplados podem continuar. A saída combinada é limitada a 64 KiB, ou 256 KiB para `mac_read_file`, com aviso de truncamento. São permitidas duas operações por destino, quatro simultâneas e até 20 inícios por minuto por identidade de hub; grants diferentes para a mesma identidade compartilham os limites.
- A tabela SQLite `ssh_audit` registra início, conta do hub, empresa, alvo, ferramenta, metadados da operação, código de saída, duração e total de bytes recebidos. Não armazena saída nem captura variáveis de ambiente. Os registros expiram em 90 dias e padrões conhecidos de segredos são ocultados no comando auditado. Para `vm_exec` e `mac_exec`, registra apenas o primeiro token válido (até 32 caracteres), o tamanho original e o HMAC-SHA256 do comando completo. Para `mac_open`, guarda apenas esquema e host da URL ou nome do app. Para `mac_read_file` e `mac_list_dir`, guarda apenas o HMAC do caminho. A migração reduz registros antigos ao mesmo formato; metadados originais indisponíveis continuam nulos. Restrinja o acesso ao SQLite e aos backups.

### WhatsApp pessoal do dono

Configure `BROKER_WHATSAPP_JSON` (ou `BROKER_WHATSAPP_FILE`) com `host`, `port`, `user`, `known_hosts_entry`, `command` e `owner_ids`. Use `command: "node /mnt/garime/pi/wa-mcp/server.js"` e IDs qualificados como `"owner_ids":["omni:ID_DO_HUB_OMNI"]`. Configure `key_file` nesse alvo com uma chave que nenhum outro alvo use. Sem essa configuração, o broker não oferece ferramentas de WhatsApp. O comando é controlado pelo operador do servidor, não pelo cliente MCP.

O broker usa o MCP stdio já instalado no destino, sem abrir outro cliente Baileys. As ferramentas `whatsapp_*` só aparecem para os donos. Cada chamada usa uma sessão SSH com até 40 segundos; o catálogo fica em cache por 10 minutos. Enviar, responder e reagir são operações diretas, sem confirmação no broker. As escritas exigem `account` (contrato do `wa-mcp/server.js`: `chat_id`, `phone`, `reply_to`, `message_uid`, `reaction`) e rejeitam campos fora do schema. Leituras e escritas são validadas contra o JSON Schema anunciado, sem aceitar propriedades extras nem em objetos aninhados; schemas compostos, referências e `patternProperties` não são publicados. O destino SSH (`host` e `user`) compartilha a cota de 10 envios/minuto e 100/hora entre todos os vínculos. A tentativa reserva cota antes das consultas preparatórias, inclusive se não chegar a enviar. A auditoria SQLite guarda conta, ferramenta, destino, hash do texto, desfecho (em escritas, `executed` exige status `sent`, `ok`, `delivered` ou `success` em `structuredContent` e um ID de mensagem, exceto em reações; `failed` indica falha explícita e `unknown` indica falta de confirmação. Leituras ficam como `executed` ou `failed` conforme a resposta MCP) e ID remoto quando disponível, mas não o texto ou a saída.
