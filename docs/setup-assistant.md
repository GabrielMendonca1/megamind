# Assistentes de instalação (canal técnico) — contrato `megamind.setup/1`

`/baixar/{completo,terminal,agente}/megamind.{sh,ps1}`: Mac Apple Silicon (bash) e Windows x64 (PowerShell). O instalador nativo é o caminho comum. Os scripts são um canal técnico, e o nativo os executa.

## Entrada (variáveis de ambiente)

| Variável | Efeito |
|---|---|
| `MEGAMIND_SETUP_RESULT` (alias `MEGAMIND_SETUP_STATUS_FILE`) | JSON final, gravado de forma atômica (tmp+rename), também em falha |
| `MEGAMIND_SETUP_CONSENT` | `migrate-legacy` (alias `replace_legacy_app`), `update-desktop`, `install-git` (alias `install_git`, só no Windows) |
| `MEGAMIND_SETUP_CHECK=1` | só inspeciona; nada é baixado nem alterado |
| `MEGAMIND_SETUP_UI=native` | não pergunta e não roda `mm login`. Sem TTY, o comportamento é o mesmo |
| `MEGAMIND_SETUP_EXPECT_ACCOUNT` | opcional: compara com `status.account.id`; nunca troca a conta |

A última linha do stdout é sempre `MEGAMIND_SETUP_RESULT <json>`, com o mesmo JSON do arquivo. As mensagens não incluem URL com query, código nem token.

## Saída

```json
{"schema":"megamind.setup/1","mode":"completo|terminal|agente","platform":"macos-aarch64|windows-x86_64",
 "outcome":"ready|personal|installed|pending|action_required|error|unsupported","code":"…","step":"preflight|git|mm|agent|desktop|login|companies",
 "retryable":false,"next":"none|open_app|login|wait_sync|consent|close_app|contact_admin|switch_account|install|manual|retry",
 "consent":["migrate-legacy"],"message":"pt-BR",
 "components":{"mm":{"state","version","expected(mínimo)"},"agent":{"state","release","expected"},
               "desktop":{"state","identity","version","expected","running","shortcut"}},
 "legacy":{"identity","version","state":"kept|moved|restored"}|null,"backup":{"path"}|null,
 "connection":{"state":"not_checked|signed_out|signed_in|login_failed","site_match","account_match","outcome",
               "companies","enrolled","live","pending","link_required","errors"}}
```

Códigos de saída: `ready`, `personal` e `installed` saem com 0; `action_required` com 3; `pending` com 4; `unsupported` com 2; `error` com 1.

| outcome / code | Quando |
|---|---|
| ready / ready, partial | sessão ativa no site certo; todas as empresas (ready) ou pelo menos uma (partial) com `enrolled` e stream `sse`, com o mm rodando (mesma regra do `mm doctor`) |
| personal / no_org | sessão ativa e nenhuma empresa além de `lumen` (Pessoal) e dos Space Passes |
| installed / installed | modo `agente` |
| pending / registered | computador registrado (`enrolled`), mas sem stream ativo: registro confirmado, ainda não conectado |
| pending / sync_pending, link_required | aguardando o hub, ou vínculo de perfil anterior que precisa ser revisto por um responsável |
| error / company_sync_error | `sync_error`, `directory_state=failed` ou stream `denied` |
| action_required / login_required, login_failed, site_mismatch, account_mismatch | a sessão nunca é trocada |
| action_required / consent_required | `consent` lista os tokens que faltam |
| action_required / app_running, foreign_app, foreign_mm, foreign_agent, git_required, permission_required, install_required | nada foi alterado |
| error / integrity, download_failed, install_failed, verify_failed, mm_status_failed, companies_failed, mm_outdated, missing_tools, internal | `retryable` indica se repetir pode resolver |
| unsupported / unsupported_platform, elevated | — |

`component.state` assume um destes valores: `current|installed|updated|outdated|damaged|missing|foreign|failed|skipped|not_checked`.

## Regras

- Os componentes vêm de caminhos canônicos, não do PATH: Mac `~/.local/bin/{mm,agent}`, Windows `%LOCALAPPDATA%\Programs\Megamind\mm.exe` e `%USERPROFILE%\.local\bin\agent.cmd`.
- mm: precisa de `mm version` ≥ `mmMinimum` em `control/setup.go` (hoje `0.3.7`; Mach-O arm64 / PE x64). Uma versão abaixo disso é atualizada pelo bootstrap oficial do site (com hash fixado) para a versão de `/mm/latest`, resolvida uma vez. Se a versão publicada não atender ao mínimo, ou se for menor que a instalada, nada é trocado (`mm_outdated` / `verify_failed`): o assistente nunca rebaixa o mm. Um mm não reconhecido (por exemplo, `dev`) é preservado.
- Agent: o launcher precisa ser reconhecido (contém `agent-update.mjs` e `OVERLAY_REPO`). Um launcher desconhecido não é executado. `agent overlay-status` deve mostrar `Release: v1.0.4 (… repo GabrielMendonca1/agent)`. Com outra tag, o Agent é atualizado pelo bootstrap v1.0.4 com hash fixado. Com `Release: unknown`, é preservado.
- Desktop: o assistente usa o tarball versionado do manifesto `app/latest.json`. O servidor confere o sha256 do arquivo e o cliente confere de novo. O pacote é instalado sem o `install.sh/ps1` upstream, que apaga o bundle e chama `-ExecutionPolicy Bypass`. Antes da troca, o pacote é preparado e validado (identidade, versão, executável arm64/x64). A versão anterior vai para `~/Library/Application Support/Megamind Setup/backup/<ts>/` ou `%LOCALAPPDATA%\Megamind Setup\backup\<ts>\`. Se a troca falhar, ela é restaurada.
- Identidades: Mac `br.com.ogtecnologia.megamind`. O legado `app.megamind.desktop` e `com.gabrielmendonca.prometheus` não são versões ordenáveis do produto atual. Windows: `herdr-app.exe` com ProductName `herdr-app`. O legado é `Programs\Megamind\Megamind.exe` com `resources\app.asar`.
- Legado: só com `migrate-legacy`. No Mac, o bundle legado em `~/Applications/Megamind.app` é movido para o backup. Em `/Applications`, fica intacto. No Windows, o app legado não é tocado e só o atalho `Megamind.lnk` que aponta para ele é trocado, com cópia guardada no backup. Perfis, projetos e sessões nunca são tocados.
- Um app aberto nunca é fechado: o assistente devolve `app_running`.
- Windows: os bootstraps filhos rodam como texto verificado (`-EncodedCommand` + `ScriptBlock`), sem `-File` e sem mudar a política de execução.

Uma indicação explícita de `link_required` ou `failed` pelo diretório prevalece sobre um registro antigo da máquina, mesmo que o último canal reportado tenha sido `sse`. Sem a indicação nova, preserva-se o comportamento compatível com clientes anteriores. Um registro sem canal ativo não comprova presença.
