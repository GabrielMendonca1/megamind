# Omni Mainframe

**Antes de atualizar este repositório, leia [MAP.md](MAP.md)**: o que cada parte é, como fazer build, deploy e o que vive só na VM.

Fork do Beszel (licença MIT original em `LICENSE`), com o Megamind do Omni no próprio hub. Código, banco e nomes internos são independentes de qualquer outra instalação.

## Instalação

- VM: `ssh garime` (ARM64). O hostname e os serviços pessoais existentes foram preservados.
- Diretório: `/opt/omni-mainframe`.
- Projeto Compose: `omni-mainframe`.
- Acesso público com login: https://mainframe.ogtecnologia.com.br/containers (sem Tailscale).
- Acesso privado alternativo: https://garime.tail091418.ts.net:8443/ (Tailscale obrigatória).
- Proxy público isolado em `/opt/omni-ingress`; configuração e rollback em [ingress/README.md](ingress/README.md).
- Hub: `127.0.0.1:8090`, publicado pelo Tailscale Serve em HTTPS 8443.
- Conta inicial: `founder@example.com`.
- Senha inicial: `USER_PASSWORD` em `/opt/omni-mainframe/.env`, permissão 0600. Não versionar nem copiar para documentação. Após alterar a senha na UI, o valor inicial não acompanha a alteração.
- Agente: socket Unix compartilhado com o hub; sem porta TCP de agente publicada.
- Volumes: `omni-mainframe_hub_data`, `omni-mainframe_agent_data`, `omni-mainframe_agent_socket`.

## Adaptações

O Megamind (MCP, chat, aprovações, matrícula de aparelhos, feed de atualização do Prometheus e login por código de e-mail) é servido pelo próprio hub em `/api/omni/*` — ver [docs/MEGAMIND-PORT.md](docs/MEGAMIND-PORT.md) e [docs/CUTOVER-megamind-go.md](docs/CUTOVER-megamind-go.md). Coleções são `omni_*` e variáveis de ambiente `OMNI_*`.

Identidade Omni com o símbolo O do site no dashboard e favicon, fundos branco puro (`#fff`) no tema claro e preto puro (`#000`) no escuro, board comercial vazio, sem o prompt de provisionamento que veio do fork e remoção da função de apagar containers. Monitoramento, alertas, integrações e agrupamento de containers reutilizam o fork existente.

O hub não monta o Docker socket. O agente monta o socket Docker com `:ro` para coletar métricas; isso não restringe os verbos da API Docker, portanto o agente ainda é um componente privilegiado. Não montar o Vault ou sessões de WhatsApp no painel. Não habilitar integrações externas sem configurar explicitamente suas credenciais.

## Operação

Skill global Pi: `/skill:omni-ops`. Fonte canônica em `/mnt/garime/Sistema/Pi/skills/omni-ops/SKILL.md`, instalada via `garime-note` e sincronizada com `~/.pi/agent/skills/omni-ops/SKILL.md` no Mac. Inclui deploy de novos projetos, diagnóstico e rollback, preservando os serviços existentes. Sessões Pi já abertas precisam de `/reload` para descobri-la.

Na VM, em `/opt/omni-mainframe`:

```sh
docker compose build hub agent
docker compose up -d --no-build hub
python3 bootstrap.py
docker compose --profile monitoring up -d --no-build agent
python3 verify.py
```

`bootstrap.py` usa a credencial inicial local, garante papel administrador e cadastra somente esta VM, escrevendo `agent.env` privado. Não usar após rotacionar senhas sem atualizar o procedimento/credencial local. `verify.py` valida login, fechamento do primeiro cadastro, coleta de containers e ausência da rota destrutiva.

Para atualizar código, preservar `.env`, `agent.env` e volumes; reconstruir as imagens e executar `docker compose --profile monitoring up -d --no-build`. Não usar `down -v`.

Para retirar apenas o mainframe, preservando seus dados:

```sh
sudo tailscale serve --https=8443 off
docker compose --profile monitoring stop
```

Não usar `tailscale serve reset`: as rotas existentes em 443 e 9443 pertencem a outros serviços.

## Verificação e limitações

Build React/Vite e binários Go passaram no Docker ARM64 com versões fixadas no `Dockerfile`. Testes de hub/config/systems/ws/heartbeat passaram com `go test -tags=testing -p 2 ./internal/hub/... ./internal/migrations/... ./internal/users/...` no estágio `builder`. A tag `testing` é obrigatória para os helpers do upstream. A raiz do monorepo não possui `.pi/checks.json`; o gate não está configurado.

`verify.py` passou após recriar o hub: login e cadastro da VM persistiram, coleta retomou, board permaneceu vazio e a rota de remoção retornou 404. HTTPS privado respondeu 200; serviços pessoais e containers `buzz-omni` permaneceram ativos.

Backups automáticos/off-site deste novo banco ainda não foram configurados. Antes de uso comercial, configurar backup do volume do hub e testar restauração isolada. O monitoramento pode incluir containers pessoais que já rodam na mesma VM; os dados exigem login. Em 15/09/2026, HTTPS público e login autenticado passaram em `verify.py`, sem alteração dos serviços pessoais ou `buzz-omni`. Cadastro inicial permanece fechado. Rate limiting ativado e IP do cliente obtido de `X-Forwarded-For` pelos proxies confiáveis; o hub permanece em loopback. Administração PocketBase (`/_` e autenticação `_superusers`) bloqueada no proxy público, disponível pelo acesso privado.

Branding publicado em 15/09/2026: build ARM64 do hub `f3bc392517da`, `verify.py` aprovado e fundos conferidos no navegador (`rgb(255, 255, 255)` / `rgb(0, 0, 0)`). Somente o hub foi recriado. Rollback visual: imagem `omni-mainframe:pre-branding-20260915`; fonte anterior em `~/.local/state/omni-mainframe/pre-branding-source.tgz` na VM. Backup PocketBase `pre_branding.zip`; não restaurar banco para reverter apenas a aparência.

Backup pontual anterior à publicação: `pre_public.zip` no armazenamento de backups do PocketBase. Configuração anterior de rate limiting/proxy em `~/.local/state/omni-mainframe/pre-public-settings.json` na VM. Isso não substitui backup automático/off-site nem teste de restauração.
