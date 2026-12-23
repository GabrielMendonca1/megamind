# Megamind hub (`server/`)

**Antes de atualizar este diretório, leia [MAP.md](MAP.md)**: o que cada parte é, como fazer build, deploy e o que vive só na VM.

Servidor Go único (PocketBase) que serve o Megamind de uma empresa: MCP, chat, aprovações, matrícula de aparelhos, feed de atualização do Prometheus, login por código de e-mail e as páginas web mínimas (entrar, redefinir senha, dispositivos, autorizar dispositivo). Começou como fork do Beszel (licença MIT original em `LICENSE`); o monitoramento do Beszel saiu deste código e, quando necessário, roda como contêiner upstream à parte.

## Instalação (Omni)

- VM: `ssh omni` (ARM64). Diretório `/opt/omni-mainframe`, projeto Compose `omni-mainframe`.
- Hub: `127.0.0.1:8090`; público em https://mainframe.ogtecnologia.com.br pelo proxy isolado em `/opt/omni-ingress`.
- Volumes: `omni-mainframe_hub_data` (banco em `/beszel_data`) e `omni-mainframe_desktop_updates`.
- Segredos só no `.env` (0600) da VM; nunca versionar.

A imagem mantém a compatibilidade com os deploys existentes: binário `/beszel`, dados em `/beszel_data`, porta 8090, `serve --http=0.0.0.0:8090` e `beszel health --url http://127.0.0.1:8090` no healthcheck.

## Operação

Na VM, em `/opt/omni-mainframe`:

```sh
docker compose build hub
docker compose up -d --no-build hub
python3 verify.py --tenant omni
```

Para atualizar, preservar `.env` e volumes; não usar `down -v`. Usuários são criados por um administrador (admin do PocketBase, `beszel superuser upsert` para o superusuário); não há cadastro aberto.

`scripts/verify-production.py` (também via `verify.py`) confere health, métodos de login, páginas, marca e APIs anônimas; com `USER_EMAIL`/`USER_PASSWORD` no ambiente, confere também o login de administrador.

Administração PocketBase (`/_` e autenticação `_superusers`) fica bloqueada no proxy público, disponível por túnel (`ssh -L 8090:127.0.0.1:8090 omni`).
