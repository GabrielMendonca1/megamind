# Instalar o Megamind em uma empresa nova

Um servidor e um banco por empresa; cada pessoa tem seu usuário e cada computador,
sua credencial. Exemplo: tenant `acme`, nome `Acme`, canal `#acme` e MCP
`https://megamind.suaempresa.com/api/acme/mcp`.

Código: <https://github.com/GabrielMendonca1/megamind>. Execute os comandos em Bash.
Troque domínio, e-mail, tenant e nome pelos seus valores. Use um slug simples,
minúsculo, como `acme`; não troque o tenant depois de começar a usar o banco.
Não copie credenciais de outra empresa nem envie segredos ao agente/chat.

## 1. Requisitos

- VM Linux amd64 (x86-64) ou arm64, Docker Engine com plugin Compose, Git,
  `curl`, `jq`, Python 3 e OpenSSL. O build compila Go e o site; reserve memória
  e disco para isso. Não há imagem pública pré-compilada pressuposta neste guia.
- Domínio com DNS A/AAAA apontando para a VM. Só publique AAAA se IPv6 funcionar.
- TCP 80 e 443 liberadas para Caddy/TLS; UDP 443 é opcional (HTTP/3).
  SSH restrito aos administradores. A porta 8090 do hub não precisa ser pública.
- No computador: Git, Node >= 22.19 (recomendado 24), npm e uma conta de modelo
  própria para o Pi. O enrollment não fornece acesso a modelos de IA.
- SMTP é opcional: o fluxo abaixo usa senha, sem SMTP.

O exemplo usa Caddy, que emite TLS automaticamente. Não exponha o PocketBase
sem TLS. Restrinja também `/_/` (painel superuser) por VPN/firewall ou pelo proxy.

## 2. Subir o servidor

Na VM:

```bash
git clone https://github.com/GabrielMendonca1/megamind.git
cd megamind
git rev-parse HEAD  # guarde a revisão instalada
cat > .env <<'EOF'
SITE_ADDRESS=megamind.suaempresa.com
MEGAMIND_TENANT=acme
MEGAMIND_NAME=Acme
MEGAMIND_GITHUB_ORG=sua-org-no-github
EOF
chmod 600 .env
```

Mesmo sem integração GitHub, declare sua própria org: para tenant desconhecido,
a org padrão ainda é `omni-ogtech`. Não coloque token no YAML versionado.

Crie `compose.yaml` na raiz do checkout:

```yaml
services:
  hub:
    image: megamind-server:local
    build:
      context: ./server
      target: hub
    restart: unless-stopped
    env_file: .env
    environment:
      APP_URL: https://${SITE_ADDRESS}
      MEGAMIND_TRUSTED_PROXY_CIDRS: 172.29.95.2/32
    volumes:
      - hub_data:/beszel_data
    networks:
      edge:
        ipv4_address: 172.29.95.3
  caddy:
    image: caddy:2-alpine
    restart: unless-stopped
    environment:
      SITE_ADDRESS: ${SITE_ADDRESS}
    ports:
      - "80:80"
      - "443:443"
      - "443:443/udp"
    volumes:
      - ./Caddyfile:/etc/caddy/Caddyfile:ro
      - caddy_data:/data
      - caddy_config:/config
    networks:
      edge:
        ipv4_address: 172.29.95.2
volumes:
  hub_data:
  caddy_data:
  caddy_config:
networks:
  edge:
    ipam:
      config:
        - subnet: 172.29.95.0/24
```

```bash
cat > Caddyfile <<'EOF'
{$SITE_ADDRESS} {
    reverse_proxy hub:8090
}
EOF
docker compose config --quiet
docker compose build hub
docker compose up -d
docker compose logs --tail=50 hub caddy
export BASE=https://megamind.suaempresa.com
export TENANT=acme
curl -fsS "$BASE/api/health"
```

Se a sub-rede conflitar com sua infraestrutura, altere os dois IPs, o CIDR da
rede e `MEGAMIND_TRUSTED_PROXY_CIDRS` juntos. Confie **somente** no IP/CIDR real
do proxy, nunca em `0.0.0.0/0`. Caddy envia `X-Forwarded-Proto: https`.
Um `403` nas rotas Megamind mesmo com credencial pode indicar proxy não confiável;
sem credencial, `401`/`403` é esperado.

`MEGAMIND_DOMAIN=megamind.suaempresa.com` é alternativa para a URL pública usada
por algumas funções, mas **não substitui `APP_URL`**: a matrícula lê `APP_URL`
para montar sua URL de aprovação. Mantenha ambos coerentes, se declarar ambos.
`MEGAMIND_ALLOW_LOCAL_HTTP=true` é exclusivamente de teste; não use em produção.
`MEGAMIND_PROJECTS_FILE` pode apontar para um `projects.json` montado read-only;
o catálogo é opcional para who/send.

## 3. Primeiro acesso: superuser e usuário humano

O binário é `/beszel` (a imagem final é scratch: não tem shell nem curl).
O superuser administra o PocketBase; **não é** a pessoa que aprova aparelhos.

```bash
read -rp 'E-mail do superuser: ' SUPER_EMAIL
read -rsp 'Senha forte do superuser: ' SUPER_PASSWORD; echo
docker compose exec -T hub /beszel superuser upsert "$SUPER_EMAIL" "$SUPER_PASSWORD"
```

Entre em `https://megamind.suaempresa.com/_/` com esse superuser. Na coleção
`users`, crie a pessoa: `email`, `password`, `passwordConfirm`, `role=admin`,
`handle=joao`, `username=joao`. O handle deve ter 2–32 caracteres, começar com
letra minúscula e conter só letras minúsculas, números e hífen. Para os demais
usuários, prefira `role=user`; `readonly` não serve para matrícula/envio.

Alternativa REST, validada sem SMTP (no mesmo terminal com BASE/TENANT definidos):

```bash
umask 077
WORK=$(mktemp -d)
read -rp 'E-mail da pessoa: ' HUMAN_EMAIL
read -rsp 'Senha forte da pessoa: ' HUMAN_PASSWORD; echo
jq -n --arg identity "$SUPER_EMAIL" --arg password "$SUPER_PASSWORD" \
  '{identity:$identity,password:$password}' > "$WORK/super-login.json"
curl -fsS "$BASE/api/collections/_superusers/auth-with-password" \
  -H 'Content-Type: application/json' -d @"$WORK/super-login.json" > "$WORK/super-auth.json"
SUPER_TOKEN=$(jq -er .token "$WORK/super-auth.json")
jq -n --arg email "$HUMAN_EMAIL" --arg password "$HUMAN_PASSWORD" \
  '{email:$email,password:$password,passwordConfirm:$password,
    username:"joao",handle:"joao",role:"admin",verified:true}' > "$WORK/human.json"
curl -fsS "$BASE/api/collections/users/records" \
  -H "Authorization: Bearer $SUPER_TOKEN" -H 'Content-Type: application/json' \
  -d @"$WORK/human.json" | jq '{id,email,role,handle}'
rm -f "$WORK/super-login.json" "$WORK/super-auth.json" "$WORK/human.json"
unset SUPER_TOKEN SUPER_PASSWORD
rmdir "$WORK"
unset WORK
```

`verified:true` é uma decisão do administrador para uma pessoa conhecida; não
é uma verificação de e-mail feita pelo serviço. Acesse `/` com **a conta humana**
e sua senha; `/megamind` é o chat, `/devices` lista/revoga aparelhos,
`/devices/approve` aprova códigos. Não use a senha/token de superuser no Pi.

Para login humano por código de e-mail, configure e teste SMTP no painel
PocketBase (Settings → Mail), e então defina `MEGAMIND_EMAIL_CODE_LOGIN=true` em
`.env` e recrie o hub com `docker compose up -d hub`. A flag sozinha não configura
SMTP. Não desative autenticação por senha antes de validar o envio/recebimento.

## 4. GitHub: org e token opcionais

Para metadados informativos da org (papéis, mantenedores) e provisionamento de
acesso SSH nominal (owners-sync):

1. Configure `MEGAMIND_GITHUB_ORG=sua-org-no-github`.
2. Adicione `MEGAMIND_GITHUB_TOKEN` em `.env` (0600): PAT classic com **repo +
   read:org**, autorizado para a org/SSO se necessário. Use conta autorizada e
   a menor abrangência possível. O token permite leitura de dados privados;
   não o distribua aos computadores dos usuários.
3. No `users`, preencha `github_login` de cada pessoa pelo superuser/admin.
4. Recrie o hub. A sincronização roda no boot e a cada 10 minutos.

Isso preenche `org_role` e mantenedores em `list_sessions` e a lista de owners usada pelo
provisionamento SSH. Não é gate de operações: `can` e `approval_request`
existem só por compatibilidade e sempre retornam autonomia (`authority:"self"`),
com ou sem GitHub. Não cria usuários humanos, não substitui enrollment e não
modifica o GitHub. A ausência de token/snapshot não bloqueia operações por uma
política de autoridade; autenticação e acesso SSH continuam necessários. Campos
vazios, `unknown` ou `org_sync_error` são informativos. Login GitHub
duplicado deixa os envolvidos com papel `unknown`, fora do owners-sync. O
catálogo opcional permite relacionar projetos e repos. Não crie snapshots de
`mm_org_access` manualmente. A integração real com GitHub não foi exercitada no
ensaio local deste guia.

## 5. Matricular um computador

### Instalar Mark/Pi no computador da pessoa

Siga o [README do Mark](https://github.com/GabrielMendonca1/mark-pi) e
[docs/mark-setup.md](https://github.com/GabrielMendonca1/mark-pi/blob/main/docs/mark-setup.md).
Com Git/Node/npm instalados (Mac/Linux):

```bash
git clone https://github.com/GabrielMendonca1/mark-pi.git "$HOME/mark-pi"
cd "$HOME/mark-pi"
node scripts/pi-overlay-update.mjs
export PATH="$HOME/.local/bin:$PATH"
pi
```

No Pi, use `/login` para autenticar **sua** conta do provedor. O updater muda o
setup local do Pi; revise o guia dele se já houver uma instalação. Instalação
limpa em outro PC/Windows não foi validada aqui; o ensaio usou o Mark já instalado
no Mac. Não é necessário Prometheus para este fluxo.

### Gerar e aprovar o código

No computador a matricular, defina BASE/TENANT e uma pasta exclusiva da empresa.
**Não execute sobre uma pasta já existente**, pois isso sobrescreveria o token.
Não use `~/.config/arca-projects` nem `~/.config/omni-megamind`.

```bash
export BASE=https://megamind.suaempresa.com
export TENANT=acme
export CONFIG_DIR="$HOME/.config/acme-megamind"
test ! -e "$CONFIG_DIR" || { echo 'Pasta já existe; pare e revise.'; exit 1; }
umask 077
mkdir -m 700 "$CONFIG_DIR"
WORK=$(mktemp -d)
export WORK
python3 - <<'PY'
import hashlib, json, os, pathlib, secrets
p = pathlib.Path(os.environ['CONFIG_DIR'])
token = secrets.token_urlsafe(32)  # 32 bytes aleatórios, base64url sem padding
(p/'token').write_text(token + '\n')
(p/'token').chmod(0o600)
(p/'config.json').write_text(json.dumps({
    'endpoint': os.environ['BASE'] + '/api/' + os.environ['TENANT'] + '/mcp',
    'token_file': str(p/'token'),
}, indent=2) + '\n')
(pathlib.Path(os.environ['WORK'])/'enroll.json').write_text(json.dumps({
    'label': 'Computador do Joao',
    'credential_hash': hashlib.sha256(token.encode()).hexdigest(),
}))
PY
curl -fsS "$BASE/api/$TENANT/devices/enrollments" \
  -H 'Content-Type: application/json' -d @"$WORK/enroll.json" > "$WORK/enrollment.json"
jq '{enrollment_id,user_code,verification_uri,expires_at,poll_interval_seconds}' \
  "$WORK/enrollment.json"
```

Abra a `verification_uri` retornada (`/devices/approve`), entre como a pessoa,
digite o `user_code`, confira o nome do computador e confirme. O código expira em
10 minutos. Só aprove aparelhos que você iniciou/reconhece.

**Contrato real:** não existe `device_code` retornado nem troca por um token novo.
O cliente gera a credencial, envia apenas seu SHA-256 e guarda o original em 0600.
A aprovação associa esse hash à pessoa. O poll autentica com o token original:

```bash
ENROLLMENT_ID=$(jq -er .enrollment_id "$WORK/enrollment.json")
curl -fsS -X POST "$BASE/api/$TENANT/devices/enrollments/$ENROLLMENT_ID/poll" \
  -H "Authorization: Bearer $(cat "$CONFIG_DIR/token")"
```

Se `pending`, aguarde **pelo menos 5 segundos** antes de repetir; não faça loop
apertado. Só prossiga em `status=approved`; o resultado traz `device_id` e
`device_expires_at`, não o segredo. `denied`/`expired` exigem nova tentativa com
nova credencial. O aparelho vale 365 dias e pode ser revogado em `/devices`.

#### Aprovação por REST (alternativa validada à UI, sem SMTP)

No computador da pessoa, autentique **a própria conta humana**, não o superuser:

```bash
read -rp 'Seu e-mail: ' HUMAN_EMAIL
read -rsp 'Sua senha: ' HUMAN_PASSWORD; echo
jq -n --arg identity "$HUMAN_EMAIL" --arg password "$HUMAN_PASSWORD" \
  '{identity:$identity,password:$password}' > "$WORK/human-login.json"
curl -fsS "$BASE/api/collections/users/auth-with-password" \
  -H 'Content-Type: application/json' -d @"$WORK/human-login.json" > "$WORK/human-auth.json"
USER_TOKEN=$(jq -er .token "$WORK/human-auth.json")
jq '{user_code,confirm:true}' "$WORK/enrollment.json" > "$WORK/approve.json"
curl -fsS "$BASE/api/$TENANT/devices/enrollments/approve" \
  -H "Authorization: Bearer $USER_TOKEN" -H 'Content-Type: application/json' \
  -d @"$WORK/approve.json"
unset USER_TOKEN HUMAN_PASSWORD
rm -rf "$WORK"  # somente o mktemp criado por este fluxo
unset WORK
```

Depois faça o poll acima (ENROLLMENT_ID deve estar definido antes de apagar WORK).
Também existem `POST .../enrollments/inspect` e `.../deny`; ambos recebem
`{"user_code":"..."}`, sem `confirm`. A UI é o caminho normal para o humano.

### Selecionar o perfil custom no Pi

O arquivo deve ter exatamente `endpoint` e `token_file` (caminho **absoluto**):

```json
{
  "endpoint": "https://megamind.suaempresa.com/api/acme/mcp",
  "token_file": "/home/joao/.config/acme-megamind/token"
}
```

```bash
ARCA_MEGAMIND_CONFIG="$HOME/.config/acme-megamind/config.json" pi
```

Apesar do nome histórico `ARCA_MEGAMIND_CONFIG`, uma pasta fora das conhecidas
seleciona perfil `custom`; o rótulo é o nome da pasta (`acme-megamind`). O caminho
seleciona a empresa, não o projeto. Use essa variável em **cada** lançamento
(pode criar um script próprio); sem ela o cliente pode escolher ARCA/Omni já
matriculado. `/megamind` mostra o diagnóstico. Não precisa de `events_url`:
o cliente deriva `/api/acme/events` do endpoint.

### Claude Code / Codex via MCP HTTP

O servidor expõe MCP por **POST** em `https://HOST/api/<slug>/mcp`, com
`Authorization: Bearer <conteúdo-do-token-file>` em todas as chamadas. É a
credencial do aparelho, não JWT humano/superuser. Protocolo anunciado:
`2025-03-26`; servidor stateless, ferramentas via JSON-RPC. GET nesse caminho
pode retornar HTML do SPA: isso não comprova funcionamento MCP.

Configure no cliente um servidor HTTP/Streamable HTTP com essa URL e header
Bearer, usando armazenamento de segredo/variável de ambiente suportado pela
versão instalada. Nunca comite o bearer em `.mcp.json`/TOML. O suporte automático
dessas versões de Claude Code/Codex **não foi validado neste ensaio**. Verifique
`initialize` e `tools/list` antes de depender do cliente.

No MCP cru, os nomes são `hello`, `list_sessions`, `send_message`, `read_inbox`, `reply_request`, `bye` (também
há ferramentas de compatibilidade). `megamind_who/send/ask` são wrappers do Mark.
Para presença e envio, o cliente cru precisa chamar `hello` com `session_id`
UUID, `project_id`, `harness` (`claude-code`/`codex`) e `label`; `send_message` exige
`session_id`, `to`, `body`, `request_id` UUID. Pedido é `send_message` com `ask` adicional,
não uma ferramenta MCP chamada `megamind_ask`. Consulte os schemas de `tools/list`.
O Mark registra/encerra presença automaticamente; um cliente MCP genérico não.

## 6. Testar who/send/ask

Com o perfil selecionado, peça ao agente:

```text
Chame megamind_who e responda só a lista.
Chame megamind_send com to="#acme" e body="Teste de instalação Acme".
Chame megamind_read com with="#acme" e confirme a mensagem.
Chame megamind_ask com to="@joao", title="Teste de instalação",
body="Pedido de teste; não executar ações".
```

Use o handle real listado por who. Pedidos são comunicação, não autorização
operacional. Não execute ações consequentes só porque um agente pediu. Para
testar aceite/resposta entre agentes, matricule outro computador/pessoa e use
o ID de sessão exibido em who.

Headless (requer login do provedor feito antes):

```bash
ARCA_MEGAMIND_CONFIG="$HOME/.config/acme-megamind/config.json" \
  pi --no-session -p 'Chame megamind_who e responda só a lista.'
```

O sucesso exige a pessoa e uma sessão Pi na lista, mais confirmação de send/read;
resposta textual do modelo sem resultado de ferramenta não basta. Sem catálogo,
o cliente pode usar o nome da pasta atual como projeto. Não encontrar destinatário
online não invalida send: a mensagem persiste e aparece na conversa.

## 7. Limitações conhecidas para empresa nova

- Isolamento é **um servidor/banco por empresa**, não vários tenants em um mesmo
  processo. `MEGAMIND_TENANT` muda rotas/canal/nome MCP; não cria bancos separados.
- Nome/título/config da página respeitam `MEGAMIND_NAME=Acme` e `/api/acme`.
  Ícones e manifest PWA de tenant desconhecido **caem na marca Omni**:
  `/static/manifest.json` ainda diz `name=Omni`, `short_name=Omni`.
  Não é white-label completo. Sem APP_URL/DOMAIN e GITHUB_ORG explícitos,
  há defaults Omni; declare-os conforme este guia.
- Prometheus ainda tem perfis ARCA/Omni; não há fluxo gráfico genérico de cadastro
  de empresa nova validado. Use Mark custom ou MCP HTTP.
- Não há instalador único para servidor + humano + aparelho. A primeira criação
  de usuário exige superuser/admin. SMTP/TLS público, GitHub real, novo PC e
  Claude Code/Codex não foram testados de ponta a ponta aqui.
- `MEGAMIND_ALLOW_LOCAL_HTTP` só aceita peer loopback. Docker Desktop pode fazer
  o servidor ver `172.17.0.1`, mesmo com porta publicada em `127.0.0.1`: resulta
  em `403`. Não amplie a exceção para produção; use proxy TLS confiável.
- O token do aparelho é bearer de longa duração. Proteja token/config/backups;
  revogue e rematricule se houver vazamento. Nunca copie o token para outra pessoa.

## 8. Atualizar e fazer rollback

Guarde revisão Git, imagem anterior e **backup consistente do volume antes** de
atualizar. Pare o hub para copiar o banco SQLite, armazenamento e metadados juntos.
Não use `docker compose down -v`.

Exemplo de backup sem montar o volume em outro container:

```bash
mkdir -p backups
chmod 700 backups
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
git rev-parse HEAD > "backups/$STAMP.revision"
docker image tag megamind-server:local "megamind-server:rollback-$STAMP"
docker compose stop hub
CID=$(docker compose ps -aq hub)
mkdir "backups/$STAMP-data"
docker cp "$CID:/beszel_data/." "backups/$STAMP-data/"
# Guarde .env, compose.yaml e Caddyfile em backup protegido também.
docker compose start hub
# Só então obtenha/revise a revisão desejada:
git fetch origin
# git checkout <revisao-revisada>
docker compose build hub
docker compose up -d --no-build hub
curl -fsS "$BASE/api/health"
```

Repita who/send após atualizar. Migrações rodam no boot. Em falha **sem migração
incompatível**, retague a imagem guardada e recrie sem rebuild:

```bash
docker image tag "megamind-server:rollback-$STAMP" megamind-server:local
docker compose up -d --no-build hub
```

Se houve migração incompatível, voltar só o binário pode não funcionar. Pare o hub,
preserve o estado com falha, restaure o backup completo em **volume novo** vazio,
aponte `hub_data` para ele e suba a imagem correspondente à revisão do backup.
Confirme o nome do volume e obtenha autorização antes de qualquer remoção/restauração
sobre dados existentes. O procedimento de atualização/rollback não foi executado
no ensaio descartável abaixo.

## Ensaio local executado (Mac arm64, 2026-10-25)

Build executado na raiz deste repo:

```bash
docker build --target hub -t megamind-server:local server/
docker image inspect megamind-server:local --format '{{.Architecture}}'
# arm64
docker volume create megamind-acme-test-data
docker run -d --name megamind-acme-test \
  -p 127.0.0.1:18095:8090 -v megamind-acme-test-data:/beszel_data \
  -e MEGAMIND_TENANT=acme -e MEGAMIND_NAME=Acme \
  -e MEGAMIND_ALLOW_LOCAL_HTTP=true -e APP_URL=http://127.0.0.1:18095 \
  megamind-server:local
```

`/beszel superuser upsert`, criação REST de `joao@example.test` com `role=admin`
e login por senha funcionaram. O primeiro enrollment HTTP direto retornou `403`
pelo peer Docker não ser loopback. O container foi recriado com o mesmo volume e
mesmas envs, acrescentando `MEGAMIND_TRUSTED_PROXY_CIDRS=172.17.0.1/32`
(gateway confirmado por `docker inspect`):

```bash
docker rm -f megamind-acme-test
docker run -d --name megamind-acme-test \
  -p 127.0.0.1:18095:8090 -v megamind-acme-test-data:/beszel_data \
  -e MEGAMIND_TENANT=acme -e MEGAMIND_NAME=Acme \
  -e MEGAMIND_ALLOW_LOCAL_HTTP=true -e APP_URL=http://127.0.0.1:18095 \
  -e MEGAMIND_TRUSTED_PROXY_CIDRS=172.17.0.1/32 megamind-server:local
```

Usou-se este proxy **somente local** em `127.0.0.1:18096` para simular o header
de um terminador TLS confiável (não testa criptografia/TLS):

```python
# /tmp/megamind-acme-validation/proxy.py — só para este teste descartável
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import http.client
class Proxy(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get('Content-Length', '0')))
        h = {k: v for k, v in self.headers.items() if k.lower() not in
             ('host', 'connection', 'x-forwarded-proto', 'x-forwarded-for')}
        h['X-Forwarded-Proto'] = 'https'
        h['X-Forwarded-For'] = '127.0.0.1'
        c = http.client.HTTPConnection('127.0.0.1', 18095, timeout=20)
        c.request('POST', self.path, body, h)
        r = c.getresponse()
        data = r.read()
        self.send_response(r.status)
        self.send_header('Content-Type', r.getheader('Content-Type', 'application/json'))
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)
        c.close()
    def log_message(self, *args): pass
ThreadingHTTPServer(('127.0.0.1', 18096), Proxy).serve_forever()
```

```bash
python3 /tmp/megamind-acme-validation/proxy.py &
PROXY_PID=$!
# Aplicados os comandos das seções 3/5 com BASE=http://127.0.0.1:18096,
# TENANT=acme, CONFIG_DIR=$HOME/.config/acme-megamind-test.
# APP_URL continuou em 18095, logo verification_uri apontou para 18095.
# A aprovação foi feita por REST em 18096, não pela UI.
ARCA_ALLOW_INSECURE_LOCALHOST=1 \
ARCA_MEGAMIND_CONFIG="$HOME/.config/acme-megamind-test/config.json" \
  pi --no-session --mode json -p 'Chame megamind_who e responda só a lista. Não use outras ferramentas.'
```

`ARCA_ALLOW_INSECURE_LOCALHOST=1` é a exceção **do cliente**, também apenas local.
Aprovação REST e poll retornaram `status=approved`; MCP initialize anunciou
`acme-megamind`, core 6 e capability `acme`. Evidência da ferramenta who:

```text
sua sessão: 01a174c1-7c55-7017-be5c-5cf87cb25748 no projeto megamind-acme-validation (você é @joao)
@joao · joao · app offline
- pi megamind-acme-validation@Mac Acme tes · pi · 01a174c1-7c55-7017-be5c-5cf87cb25748 · megamind-acme-validation · sem nota · 0min · você
```

`app offline` significa ausência do app desktop, não falha do Pi.
Send para `#acme` gerou a mensagem `8iul71w0te3n386`; `megamind_read` confirmou
`Teste local de instalação Acme: mensagem recebida.` na conversa.
`megamind_ask` a `@joao`, action `other`, criou `x6rycorxenv42om`; a conta humana
encerrou-o por REST em `POST /api/acme/approvals/x6rycorxenv42om/decide`, body
`{"decision":"denied","confirm":true,"note":"Encerrando teste local sem ação."}`.
Retornou `status=denied`, `authority=required`. Uma tentativa com `rejected`
retornou `400`: os valores válidos são `approved`/`denied`.

Checks existentes executados no estágio builder Linux arm64, com Go 1.26.3:

```bash
GOTOOLCHAIN=go1.26.3 go test -tags=testing -p 2 \
  ./internal/megamind/... ./internal/hub/... \
  -run 'Test(ServerTenantBranding|Megamind|OmniDevice|EmailCode|Config)'
```

Passaram. Build do site passou no Docker (aviso de chunks grandes).
A UI de aprovação foi conferida no código/rotas, não exercitada em navegador.
Limpeza do ensaio: encerrado o proxy, removidos container, volume temporário,
imagem auxiliar de testes, `/tmp/megamind-acme-validation` e
`~/.config/acme-megamind-test`. A imagem `megamind-server:local` do build foi mantida.
