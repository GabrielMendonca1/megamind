# Instalador nativo do Megamind

"Instalar Megamind" é um aplicativo normal — `.dmg` no Mac Apple Silicon, `.exe` no Windows x64 — para quem não usa Terminal. Ele executa os assistentes gerados pelo control (`/baixar/{completo,terminal,agente}/megamind.{sh,ps1}`), embutidos no pacote durante o build com o SHA-256 fixado, e mostra o resultado em telas com uma ação por situação.

Os três assistentes são locais. Eles baixam os componentes necessários e verificam os hashes dos scripts de instalação de `mm` e Agent antes de executá-los. O instalador não pede senha, não pede elevação, não muda política de execução nem desliga Gatekeeper ou SmartScreen, e não troca conta, site ou sessão sozinho.

## Fluxo para a pessoa

1. Baixa o pacote no site e abre normalmente (Gatekeeper ou SmartScreen validam a assinatura de produção).
2. O app confere o próprio pacote: hash do manifesto compilado no binário → manifesto → assistentes. Se algo não bater: "Instalador danificado", e nada é executado.
3. **Verificação** (`MEGAMIND_SETUP_CHECK=1`, nada é alterado): mostra o estado atual. Esta etapa também cuida da **reabertura**: se a pessoa abrir o instalador de novo depois de instalar, entrar ou esperar a equipe, vê onde parou, sem refazer nada.
4. **Instalação**: "Instalar tudo (recomendado)", com opções avançadas "Sem o aplicativo" e "Só o Agent". O modo escolhido fica salvo para a próxima abertura.
5. **Consentimento**: se o assistente pedir (`migrate-legacy`, `update-desktop`, `install-git`), o app explica o que vai acontecer e só executa de novo, com o token, depois de um clique explícito em "Permitir e continuar".
6. **Entrar**: etapa separada. O app roda `mm login --site <site>` do binário no caminho conhecido. O mm abre o navegador. A saída do login, que contém o link de entrada, não vai para log, tela ou relatório. O link fica só em memória, para "Abrir o navegador de novo", e somente se apontar para o site do pacote.
7. **Conexão**: nova verificação depois do login. Os estados são: pronto (conexão ativa), registrado sem conexão ativa, pendente de sincronização, vínculo necessário, uso pessoal sem equipe, erro de empresa, site ou conta diferente. Pendências são verificadas de novo automaticamente (15 s, até 8 vezes) e nunca aparecem como sucesso.

Recuperação sem comandos: "Tentar novamente", "Verificar novamente", "Entrar", "Salvar relatório…" (log já redigido), "Abrir página de download" e "Abrir site do Git" (Windows). Ao cancelar ou fechar durante a execução, o app pede confirmação e encerra o processo filho; o que já estava instalado é mantido.

Na tela de sucesso, "Abrir Megamind" abre somente o app atual: no Mac pelo bundle id `br.com.ogtecnologia.megamind` (nunca o legado `app.megamind.desktop`) e no Windows por `%LOCALAPPDATA%\Programs\herdr-app\herdr-app.exe` com `ProductName` `herdr-app`.

Os textos de todas as telas ficam em `shared/ux.json`, usados pelas duas plataformas. Validação automática: toda tela tem saída, nenhum texto manda rodar comando e "Abrir Megamind" não aparece fora de sucesso. As telas de sucesso não dizem "conectado" nem "online": "pronto" exige registro (`enrolled`) e stream ativo no momento da verificação, conforme o contrato.

## Contratos

### Com o assistente (`megamind.setup/1`)

Execução:

- **Mac:** `/bin/bash <arquivo verificado>`.
- **Windows:** `powershell.exe -NoProfile -NonInteractive -EncodedCommand <loader>`. O loader relê o arquivo, confere o SHA-256 e executa o texto com `[ScriptBlock]::Create`. Não usa `-ExecutionPolicy Bypass` nem `-File`. AMSI e Constrained Language continuam valendo.

Nos dois sistemas, o stdin fica fechado, não há TTY nem janela de console, o diretório de trabalho é temporário e privado, e o ambiente é fixo: o app remove `DYLD_*`, `HERDR_*`, `AGENT_VERSION` e `MEGAMIND_*` herdados.

Variáveis de ambiente:

- `MEGAMIND_SETUP_UI=native`
- `MEGAMIND_SETUP_RESULT=<arquivo>`
- `MEGAMIND_SETUP_CHECK=1`, na verificação
- `MEGAMIND_SETUP_CONSENT=<tokens>`, só depois do clique

Leitura do resultado: primeiro o arquivo. A última linha `MEGAMIND_SETUP_RESULT {json}` do stdout é só fallback e é omitida do log.

Regra de sucesso: `schema == "megamind.setup/1"`, `mode` e `platform` (`macos-aarch64` ou `windows-x86_64`) iguais aos esperados, e `outcome` coerente com o código de saída. Coerência:

| outcome | saída |
|---|---|
| ready, personal, installed | 0 |
| action_required | 3 |
| pending | 4 |
| error | 1 |
| unsupported | 2 |

`installed` só vale no modo `agente`. Qualquer divergência, JSON ausente ou JSON inválido resulta em "Não foi possível confirmar o resultado", nunca em sucesso. Um `code` desconhecido usa a tela genérica do `outcome`. Tokens de consentimento fora da lista `migrate-legacy`, `update-desktop` e `install-git` nunca são oferecidos.

### Com o control (ver [publicação e reversão](../control/native-downloads.md))

Saída do build: `dist/<canal>/<plataforma>/{<pacote>, manifest.json, SHA256SUMS}`.

- **Pacote no Mac:** `Megamind-Instalador-<versão>[-dev]-macos-arm64.dmg`, contendo `Instalar Megamind.app` (`br.com.ogtecnologia.megamind.installer`; em dev, `….installer.dev`).
- **Pacote no Windows:** `Megamind-Instalador-<versão>[-dev]-windows-x64.exe`.

Esquema do `manifest.json` (`pack/manifest.go`):

```json
{
  "schema": "megamind.installer.v1",
  "channel": "prod",
  "platform": "macos-arm64",
  "version": "0.1.0",
  "site": "https://<origem exata usada como @SITE@>",
  "assistants": {
    "completo": {"file": "completo.sh", "sha256": "<hex>"},
    "terminal": {"file": "terminal.sh", "sha256": "<hex>"},
    "agente":   {"file": "agente.sh",   "sha256": "<hex>"}
  },
  "package": {"file": "Megamind-Instalador-0.1.0-macos-arm64.dmg", "sha256": "<hex>", "size": 123},
  "signing": {"kind": "developer-id", "team_id": "ABCDE12345"}
}
```

No Windows, `signing` é `{"kind":"authenticode","thumbprint":"<SHA1>"}`. No canal dev, `kind` é `adhoc` (Mac) ou `none` (Windows), sem identidade. O manifesto embutido no pacote é o mesmo, sem `package` e sem `signing`.

O control só deve oferecer o pacote quando todas estas condições valerem:

- `channel == "prod"`
- assinatura `developer-id` (Mac) ou `authenticode` (Windows)
- `site == issuer`
- `package.sha256` igual ao arquivo servido
- cada `assistants.<modo>.sha256` igual ao hash dos bytes que `/baixar/<modo>/megamind.<ext>` serve naquele momento

Qualquer mudança no assistente ou no manifesto de versões, por exemplo uma nova release do Desktop no modo `completo`, exige um pacote novo. `go run ./pack check --dir DIR` valida um diretório de release.

## Canais e build

| | dev | prod |
|---|---|---|
| Assinatura | Mac ad hoc / Windows nenhuma | Developer ID + hardened runtime + notarização + staple / Authenticode SHA-256 + timestamp |
| Pins dos assistentes | opcional | obrigatório (`--pins`, formato `sha256sum`, revisado) |
| Site | https qualquer | DNS público, porta padrão (sem `.test`, `localhost` ou IP) |
| Nome / identidade | sufixo `-dev`, bundle `.dev`, faixa vermelha "não distribuir" | sem sufixo |
| Sem material de assinatura | n/a | **falha antes de compilar** |

```sh
# dev (local ou CI, sem segredos)
installer/macos/build.sh --channel dev --version 0.1.0 --site https://megamind.example.com --from DIR
pwsh installer/windows/build.ps1 -Channel dev -Version 0.1.0 -Site https://megamind.example.com -From DIR
# DIR/<modo>/megamind.<ext>, ou --fetch para baixar de <site>/baixar/<modo>/megamind.<ext>

# verificação (somente leitura)
installer/scripts/verify-macos.sh dist/dev/macos-arm64 --expect-site https://…
pwsh installer/scripts/verify-windows.ps1 -Dir dist/dev/windows-x64 -ExpectSite https://…
```

Produção é manual e fica fora do CI. A assinatura é opcional para desenvolvimento e obrigatória só no canal prod: sem o material abaixo, o build prod falha antes de compilar, e o build dev nunca usa identidade real. Mesmo um pacote prod assinado só aparece em `/baixar` depois que a operação configura `CONTROL_SETUP_MAC_PIN` / `CONTROL_SETUP_WINDOWS_PIN` (vazios por padrão) conforme [publicação e reversão](../control/native-downloads.md).

- **Mac:** requer `MEGAMIND_MAC_SIGN_IDENTITY` ("Developer ID Application: …"), `MEGAMIND_MAC_TEAM_ID` e `MEGAMIND_NOTARY_PROFILE` (perfil do `notarytool` já existente no keychain da máquina de release).
- **Windows:** requer o próprio Windows, `MEGAMIND_WIN_CERT_THUMBPRINT` (certificado com chave privada no repositório de certificados), `MEGAMIND_WIN_TIMESTAMP_URL` e `signtool.exe`.

Os scripts assinam e verificam localmente, mas não publicam. Os `verify-*` de prod exigem, além dos itens acima:

- **Mac:** TeamIdentifier igual ao do manifesto, `spctl` aceitando o app e o DMG e `stapler validate`.
- **Windows:** `Get-AuthenticodeSignature Valid`, com thumbprint igual ao do manifesto e timestamp.

## Testes

- **`tests/run.sh`:** suíte local completa, sem rede além do NuGet de referência do net48. Cobre:
  - `go test` e o validador da UX
  - sintaxe dos scripts
  - staging dos templates reais de `control/web/setup` (somente leitura)
  - prod falhando fechado em quatro casos
  - testes do core em Swift e C#, com os mesmos vetores de `shared/cases.json`: apresentação, redação e link de login
  - processo filho real: stdin fechado, ambiente filtrado, fallback do stdout e neto segurando o pipe sem travar
  - loader PowerShell real via `pwsh`: propagação de código de saída, script alterado recusado com 97, BOM, `throw` e saída 0 sem resultado não contando como sucesso
  - build dev nas duas plataformas, mais os verify
  - app, assinatura e DMG adulterados sendo recusados
- **`tests/probe-assistant.sh <megamind.sh> [modo]`:** executa um assistente real gerado pelo control em modo de verificação, com `HOME` descartável e `PATH` mínimo, e mostra a tela que o app exibiria.
- **CI (`.github/workflows/installer.yml`):** `macos-latest` roda `tests/run.sh` (pack, cores Swift e C#, build dev ad hoc com verify) e o contrato do control (`MM_TEST_NATIVE_CONTRACT=1`). `windows-latest` roda `go test` do pack, o core com o Windows PowerShell 5.1 real, o build dev sem assinatura com verify (inclusive a autoverificação do `.exe`) e prod falhando fechado. Sem segredos. Os pacotes dev ficam só como artifacts do Actions (7 dias), com sufixo `-dev` e faixa "não distribuir"; nunca viram release nem são servidos pelo control.

## Limitações conhecidas

Nada abaixo foi validado; ainda depende de execução real:

- A interface nunca foi aberta: nem a janela AppKit nem a WinForms. O build compila, mas layout e fluxo visual não foram vistos.
- Não houve teste em Windows real nesta rodada. O loader foi testado com `pwsh` 7 no Mac; o CI Windows cobre o PowerShell 5.1.
- Não houve assinatura, notarização nem verificação Gatekeeper/SmartScreen reais.
- Os assistentes de produção só passaram pela sonda em modo de verificação, num `HOME` limpo. Instalação, consentimento e login reais não foram executados.
- `install-git` usa WinGet. O próprio Windows pode mostrar UAC para o Git; o instalador nunca eleva por conta própria.
