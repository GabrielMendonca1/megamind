# Como funciona: uma conta

Há uma conta só: a **conta Megamind**, a mesma do site
(megamind.ogtecnologia.com.br). Não existe uma conta da CLI separada da do
site, nem um login por empresa ou por integração.

```
conta Megamind (site)                    mm login: o único lugar para entrar
 ├─ empresas (Omni, ARCA, ...)           vêm da conta; cada uma tem seu hub
 │   └─ aparelho (este computador)       o mm registra um aparelho por empresa
 ├─ área pessoal                         suas sessões fora das empresas; só você vê
 └─ integrações                          mm integrations
     ├─ Duet                             conectar no Duet = autorizar com a mesma conta
     └─ Claude Code, Codex, Gemini,      o mm como servidor MCP desses clientes
        Antigravity, Muse, Pi
```

## Entrar

- `mm login` abre o navegador no site; você entra com a conta Megamind e o mm
  recebe a sessão. Empresas, aparelhos e a área pessoal se ajustam sozinhos.
- No Desktop, o botão **Entrar** roda `mm login`. O app não tem login próprio.
- `mm logout` sai da conta neste computador (revoga os aparelhos).

## Ver o estado

`mm` sem argumentos mostra tudo numa linha, com o próximo passo exato:

```
Conta: Gabriel <g@exemplo.com> · empresas: ARCA, Omni · integrações: Duet, Claude Code, Codex, Pi · tudo pronto
Conta desconectada (g@exemplo.com) · empresas: ARCA, Omni · integrações: Claude Code, Codex, Pi · próximo: mm login
```

- `mm status` começa com a mesma linha e segue com os detalhes.
- `mm integrations --json` traz o bloco `account` (estado, resumo, próximo
  comando, empresas), que o Desktop espelha: "Conta desconectada · Entrar".
- `mm doctor` explica o que falta em cada empresa.

## Quando a conta cai

Se o site encerra a sessão (senha trocada, sessão revogada, atualização que
perdeu o login), o mm não apaga nada: os aparelhos continuam válidos e as
sessões abertas seguem funcionando. Ele só deixa de falar com o site e com os
hubs em seu nome até você entrar de novo. O estado vira `signed_out`, o mm
avisa (linha do `mm`, `mm integrations`, evento `account` para o Desktop, que
mostra o aviso uma vez com o botão Entrar) e o próximo passo é sempre
`mm login`.

## Estados da conta (`account.state`)

| estado | significa | próximo passo |
|---|---|---|
| `connected` | conta ativa | o que `mm doctor` indicar, ou nada |
| `signed_out` | o site encerrou a sessão | `mm login` |
| `none` | nunca entrou neste computador | `mm login` |
| `signing_in` | entrada em andamento no navegador | terminar no navegador |
