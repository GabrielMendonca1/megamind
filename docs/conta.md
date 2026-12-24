# Como funciona: uma conta

Em cada servidor há uma conta só: a **conta Megamind**. O servidor é o da sua
equipe (`megamind.suaempresa.com`). Não existe uma conta da CLI separada, nem um
login por empresa ou por integração.

Quem participa de empresas com servidores diferentes entra em cada um, e o mm
junta tudo numa conta só neste computador: `mm login` com outro endereço
acrescenta as empresas daquele servidor. O e-mail pode ser outro em cada um. Um
servidor fora do ar, ou que encerrou a sessão, não muda nada nos outros.

```
conta Megamind (servidor)                mm login: o único lugar para entrar
 ├─ empresas (Omni, ARCA, ...)           vêm da conta
 │   └─ aparelho (este computador)       o mm registra um aparelho por empresa
 ├─ área pessoal (mm home)               suas sessões fora das empresas; só você vê
 └─ integrações                          mm integrations
     ├─ agentes pessoais                 Duet, Muse...: cada um autorizado com a mesma conta
     └─ Claude Code, Codex, Gemini,      o mm como servidor MCP desses clientes
        Antigravity, Muse, Pi
```

## Entrar

- `mm login megamind.suaempresa.com` abre o navegador no servidor; você entra
  com um código por e-mail, um link ou uma senha, e o mm recebe a sessão. Empresas, aparelhos e a área pessoal se ajustam sozinhos.
- No Desktop, o botão **Entrar** roda `mm login`. O app não tem login próprio.
- `mm logout` sai de todos os servidores neste computador (revoga os aparelhos);
  `mm logout megamind.suaempresa.com` sai de um só.
- As sessões pessoais (fora dos projetos das empresas) ficam só neste computador. Para
  os seus agentes alcançarem essas sessões, escolha um servidor com `mm home ENDEREÇO`: pode
  ser um só seu, sem empresa nenhuma. O mm nunca escolhe sozinho, para que o servidor de uma
  empresa não veja o que você faz fora dela. `mm home` mostra qual é, `mm home none` desfaz.

## Ver o estado

`mm` sem argumentos mostra tudo numa linha, com o próximo passo exato:

```
Conta: Gabriel <g@exemplo.com> · empresas: ARCA, Omni · integrações: Claude, Claude Code, Codex, Pi · tudo pronto
Conta desconectada (g@exemplo.com) · empresas: ARCA, Omni · integrações: Claude Code, Codex, Pi · próximo: mm login
```

- `mm status` começa com a mesma linha e segue com os detalhes.
- `mm integrations --json` traz o bloco `account` (estado, resumo, próximo
  comando, empresas), que o Desktop espelha: "Conta desconectada · Entrar".
- `mm doctor` explica o que falta em cada empresa.

## Quando a conta cai

Se o servidor encerra a sessão (sessão revogada, atualização que
perdeu o login), o mm não apaga nada: os aparelhos continuam válidos e as
sessões abertas seguem funcionando. Ele só deixa de falar com o servidor
em seu nome até você entrar de novo. O estado vira `signed_out`, o mm
avisa (linha do `mm`, `mm integrations`, evento `account` para o Desktop, que
mostra o aviso uma vez com o botão Entrar) e o próximo passo é sempre
`mm login`. Com mais de um servidor, só as empresas daquele esperam por
`mm login ENDEREÇO`; a conta continua `connected`.

## Estados da conta (`account.state`)

| estado | significa | próximo passo |
|---|---|---|
| `connected` | conta ativa | o que `mm doctor` indicar, ou nada |
| `signed_out` | o servidor encerrou a sessão | `mm login` |
| `none` | nunca entrou neste computador | `mm login` |
| `signing_in` | entrada em andamento no navegador | terminar no navegador |
