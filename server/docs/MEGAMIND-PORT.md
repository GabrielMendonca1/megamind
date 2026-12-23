# Port do Megamind — Mainframe da ARCA → Omni Mainframe

Branch: `feat/megamind-port`. Substitui o servidor Python do Omni Megamind
(127.0.0.1:8742) pelo gateway Go do próprio hub, publicado em `/api/omni/*`.
A sequência de cutover na VM está em [CUTOVER-megamind-go.md](CUTOVER-megamind-go.md).

## O que foi copiado

Fonte: `/Users/biel/ARCA/plataforma/mainframe-chat/beszel-arca`, branch
`feat/megamind-activity-attachments`, commit **e8ab133** ("docs: registro do deploy
de anexos do chat e prévia do prompt (2026-10-08)"). A árvore foi copiada por `rsync`
sobre a árvore do Omni (mesma base Beszel 0.18.7), excluindo `.git`, `node_modules`,
`dist`, os arquivos só do Omni (`Dockerfile`, `compose.yaml`, `bootstrap.py`,
`verify.py`, `ingress/`, `README.md`, `docs/`, `dockerfile_*`, `.env*`,
`.gitignore`, `.dockerignore`) e o que é exclusivo do repositório da ARCA
(`.github/`, `Makefile`, `i18n.yml`, `supplemental/`, `.goreleaser.yml`,
`SECURITY.md`, `deploy-compose.yml`, `readme.md`).

Entrou no Omni:

- `internal/hub/omni_*.go` (31 arquivos + testes): gateway MCP v6, chat com anexos,
  aprovações/pedidos, matrícula e revogação de aparelhos, eventos SSE, prioridades,
  projetos e contexto de repo, feed de atualização do desktop, apontamento de horas.
- `internal/hub/auth_email_code.go` (+ teste): login por código de e-mail.
- `internal/migrations/omni_*.go` (15): coleções `omni_*` — rodam no boot do hub.
- UI: `internal/site/src/components/routes/{megamind,projects,devices}.tsx`,
  `internal/site/src/components/omni/*`, `login/email-code-form.tsx`,
  `internal/site/src/lib/omni-{api,hooks,tasks}.ts`, rotas em `router.tsx`/`main.tsx`,
  itens de menu na `navbar.tsx`, bloco do Megamind na home.
- `internal/hub/{api,collections,hub,server}.go`: registro do gateway, OTP dos users,
  rate limit do login por código e a flag `OMNI_EMAIL_CODE_LOGIN` exposta ao frontend.
- `react-markdown` no `package.json`/`bun.lock` (prévia do prompt no chat).

## Identidade do Omni preservada

Restaurados da versão do Omni após o `rsync` (`git checkout HEAD -- <arquivo>`):

- `internal/site/src/components/logo.tsx`, `footer-repo-link.tsx`,
  `public/static/{icon.png,icon.svg,manifest.json}`, `index.html` (símbolo O, títulos
  "Omni", favicon com badge de sistemas fora do ar).
- `internal/site/src/index.css`: fundos branco puro (`#fff`) e preto puro (`#000`).
- Títulos "Omni" em `routes/{home,containers,integrations,smart}.tsx`,
  `routes/settings/layout.tsx`, `routes/system/use-system-data.ts`,
  `login/login.tsx`, `routes/megamind.tsx`, `routes/projects.tsx`, `routes/devices.tsx`.
- `add-system.tsx` e `install-dropdowns.tsx`: sem o prompt de provisionamento da ARCA.
- `containers-table/containers-table.tsx`, `routes/containers.tsx` e `internal/hub/api.go`:
  sem a função de apagar containers (`internal/hub/container_remove.go` foi removido;
  a rota `DELETE /api/beszel/containers/remove` não existe). Os textos
  correspondentes seguem obsoletos nos `.po`.
- `internal/migrations/board_items.go`: board comercial **vazio** (sem o seed de
  clientes da ARCA); `initial-settings.go` com `AppName = "Omni"`.
- `internal/site/src/lib/container-groups.ts` e `lib/utils.ts` (agrupamento legado e
  favicon do Omni).

Removido do que veio da ARCA: `internal/site/public/static/arca-projects-client.zip`
e `arca-client-download.tsx` — é o instalador do cliente Python da ARCA, com marca e
endpoint da ARCA dentro do ZIP. O card "Conectar este computador" na página de
Dispositivos agora explica o fluxo pelo Prometheus.

## Prefixo público e marca

`internal/hub/company.go` concentra o que é público:

| Constante | Valor |
| --- | --- |
| `companyName` | `Omni` |
| `companyAPIPrefix` | `/api/omni` |
| `companyDomain` | `mainframe.ogtecnologia.com.br` |
| `companyBaseURL` | `https://mainframe.ogtecnologia.com.br` |
| `companyMCPServerName` | `omni-megamind` |

Usadas no grupo de rotas (`omni_gateway.go`), no feed de atualização
(`omni_desktop_updates.go`), na detecção de upload do chat, no nome do canal de grupo,
no `serverInfo` do handshake MCP e no e-mail de código de acesso (logo + marca).
Nenhuma rota com o prefixo antigo restou no código fora do histórico do git.

Rotas publicadas: `POST /api/omni/mcp`, `GET /api/omni/events`,
`POST /api/omni/chat` (+ `GET /api/omni/chat/channels`,
`GET /api/omni/chat/{message_id}/attachments/{name}`),
`POST /api/omni/approvals/{id}/decide`, `POST /api/omni/projects/sync`,
`/api/omni/devices...` (lista, revogação, matrícula: `enrollments`,
`enrollments/{id}/poll`, `enrollments/{inspect,approve,deny}`) e
`GET|PUT /api/omni/desktop/updates/{canal}/{arquivo}`.

### Nomes internos

O port chegou com os nomes da origem (`arca_*`, `ARCA_*`, canal `arca`,
`capabilities.arca`). Desde a branch `isolate/omni-names` tudo é `omni`:

- **Coleções** `omni_*` (renomeadas no banco existente pela migração
  `0_omni_from_arca.go`). Em especial `omni_chat_messages` e `omni_approvals`, que o
  Prometheus lê direto por `/api/collections/.../records`.
- **Variáveis de ambiente** `OMNI_*` (configuração de servidor; ver abaixo).
- **Identificadores internos** em Go/TS (`omni*`, `useOmniFeed`, `OMNI_FIELDS`), o id
  do canal de grupo `omni` e a chave `capabilities.omni` do handshake MCP — ambos
  lidos pelos clientes (Prometheus e Pi).
- Caminho padrão `/var/lib/omni/desktop-updates` quando `OMNI_DESKTOP_UPDATES_DIR`
  não está definido (o compose define `/desktop-updates`).

## Env que o deploy precisa

No `.env` do hub em `/opt/omni-mainframe` (0600, não versionado; os comentários no
`compose.yaml` repetem esta lista):

| Variável | Para quê |
| --- | --- |
| `OMNI_EMAIL_CODE_LOGIN=true` | login por código de e-mail (exige SMTP no PocketBase) |
| `OMNI_TRUSTED_PROXY_CIDRS` | CIDRs do proxy TLS: `127.0.0.1/32,10.0.0.10/32` |
| `OMNI_DESKTOP_UPDATES_DIR=/desktop-updates` | diretório do feed de atualização |
| `OMNI_DESKTOP_PUBLISH_TOKEN` | token do CI para `PUT` dos instaladores (vazio desliga o upload) |
| `OMNI_PROJECTS_FILE` ou `OMNI_PROJECTS_URL`(+`OMNI_PROJECTS_TOKEN`) | catálogo `projects.json` (opcional; sem isso o cron de import não roda) |
| `OMNI_GITHUB_TOKEN` | leitura de `STATUS.md`/contexto dos repos (opcional) |
| `OMNI_ALLOW_LOCAL_HTTP` | só para teste em loopback; não usar em produção |

`compose.yaml` ganhou o volume `desktop_updates` montado em `/desktop-updates` no hub.
Nenhum segredo entra no repositório.

## Mudança no Caddy

`ingress/Caddyfile`: removidos os três `handle` que iam para `127.0.0.1:8742`
(`/api/omni/mcp` com `rewrite * /mcp`, `/api/omni/desktop/updates/*` e
`/api/devices/*`). Tudo passa pelo `reverse_proxy 127.0.0.1:8090`. O bloco que
devolve 404 para `/_`, `/_/*` e `/api/collections/_superusers/*` e os headers de
segurança continuam iguais. `/api/devices/*` deixa de existir no proxy: o cliente usa
`/api/omni/devices/...`.

## Deploy na VM Omni

```sh
ssh omni
cd /opt/omni-mainframe
# backup do volume do hub e do Caddyfile antes de tudo (ver CUTOVER-megamind-go.md)
git fetch && git checkout feat/megamind-port
# acrescentar as OMNI_* ao .env (0600)
docker compose build hub
docker compose up -d --no-build hub          # migrações omni_* rodam no boot
docker compose logs --tail 50 hub
python3 verify.py                            # login, cadastro fechado, board vazio, rota de remoção 404
# feed de atualização: copiar os instaladores para o volume omni-mainframe_desktop_updates
# SMTP e usuários (sócios) pela UI admin, por túnel: ssh -L 8090:127.0.0.1:8090 omni e http://127.0.0.1:8090/_/
sudo install -m 0644 ingress/Caddyfile /opt/omni-ingress/Caddyfile
cd /opt/omni-ingress && docker compose exec caddy caddy validate --config /etc/caddy/Caddyfile \
  && docker compose exec caddy caddy reload --config /etc/caddy/Caddyfile
cd /opt/omni-projects/megamind && docker compose stop   # desliga o Python (não remover volume)
```

`bootstrap.py` não muda. As migrações `omni_*` são idempotentes e criam só coleções
novas; o painel, alertas e containers existentes não são tocados.

## Rollback

1. Restaurar o Caddyfile anterior (com os três `handle` para `127.0.0.1:8742`) e
   recarregar o Caddy:
   ```sh
   sudo install -m 0644 /opt/omni-ingress/Caddyfile.bak.pre-megamind /opt/omni-ingress/Caddyfile
   cd /opt/omni-ingress && docker compose exec caddy caddy reload --config /etc/caddy/Caddyfile
   ```
2. Subir o Python de novo: `cd /opt/omni-projects/megamind && docker compose start`.
3. Voltar o hub: `cd /opt/omni-mainframe && git checkout main && docker compose build hub && docker compose up -d --no-build hub`.

As coleções `omni_*` criadas pelas migrações ficam no banco; sem o código novo elas
são apenas tabelas inertes e o painel antigo segue funcionando. Não usar `down -v`.

## Verificação feita no Mac

| Comando | Resultado |
| --- | --- |
| `go build ./...` | ok |
| `go vet -tags=testing ./internal/hub/...` | ok |
| `GOTOOLCHAIN=go1.26.3 go test -tags=testing -p 2 ./internal/hub/...` | passa, exceto `TestAgentWebSocketIntegration/empty_fingerprint...` e `TestMultipleSystemsWithSameUniversalToken` — falham igual na árvore da ARCA (upstream, sem relação com o port) |
| `cd internal/site && bun install --frozen-lockfile && bun run build` | ok |
| `npx tsc --noEmit` | sem erros |
| busca pelo prefixo de rota antigo no código | nenhuma ocorrência |

O Go local é 1.27.1; com ele o `encoding/json` v2 estoura a pilha dentro do
PocketBase 0.36.8 (mesma falha na árvore da ARCA), por isso os testes rodam com
`GOTOOLCHAIN=go1.26.3`, a mesma versão fixada no `Dockerfile`.
