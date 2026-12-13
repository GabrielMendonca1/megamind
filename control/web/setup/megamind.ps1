# Megamind for Windows x64. Use a normal, non-elevated PowerShell.
& {
$ErrorActionPreference = 'Stop'
$arch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
if ($env:OS -ne 'Windows_NT' -or $arch -ne 'AMD64') { throw 'Use Windows x64.' }
$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
if ((New-Object Security.Principal.WindowsPrincipal($identity)).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { throw 'Reabra o PowerShell como usuario normal.' }
$site = '@SITE@'
$mode = '@MODE@'
$work = Join-Path ([IO.Path]::GetTempPath()) ('megamind-' + [guid]::NewGuid())
$oldPath = $env:Path
$oldVersion = $env:AGENT_VERSION
$oldFeed = $env:HERDR_RELEASES_URL
$ps = if ($PSVersionTable.PSEdition -eq 'Core') { Join-Path $PSHOME 'pwsh.exe' } else { Join-Path $PSHOME 'powershell.exe' }
function Has-App($name) { return [bool](Get-Command $name -CommandType Application -ErrorAction SilentlyContinue) }
function Install-Part($part,$url,$sha) {
    Write-Host "Instalando $part..."
    $script = Join-Path $work "$part.ps1"
    & curl.exe -qfsSL --proto '=https' --proto-redir '=https' --retry 2 --max-time 90 $url -o $script
    if ($LASTEXITCODE -ne 0) { throw "Falha ao baixar $part. Tente novamente." }
    if ((Get-FileHash -LiteralPath $script -Algorithm SHA256).Hash -ne $sha) { throw "Integridade de $part nao confirmada. Baixe o instalador novamente." }
    & $ps -NoProfile -File $script
    if ($LASTEXITCODE -ne 0) { throw "Falha em $part. Confira a mensagem e execute o assistente novamente." }
}
New-Item -ItemType Directory -Path $work | Out-Null
try {
    if (!(Has-App 'curl.exe') -or !(Has-App 'tar.exe')) { throw 'Windows precisa de curl.exe e tar.exe.' }
    $env:Path = "$env:LOCALAPPDATA\Programs\Megamind;$env:USERPROFILE\.local\bin;$env:Path"
    if (!(Has-App 'git.exe')) {
        if (!(Has-App 'winget.exe') -or (Read-Host 'Instalar Git for Windows via WinGet? [s/N]') -notmatch '^(s|sim)$') { throw 'Instale https://git-scm.com/downloads/win e reabra o assistente.' }
        & winget.exe install --id Git.Git --exact --source winget
        if ($LASTEXITCODE -ne 0) { throw 'Confira a instalacao do Git.' }
        $env:Path += ";$env:ProgramFiles\Git\cmd;$env:LOCALAPPDATA\Programs\Git\cmd"
        if (!(Has-App 'git.exe')) { throw 'Reabra o terminal para reconhecer o Git e repita a instalacao.' }
    }
    if ($mode -ne 'agente' -and !(Has-App 'mm.exe')) {
        Install-Part 'mm' "$site/install.ps1" '@MM_SHA@'
        if (!(Has-App 'mm.exe')) { throw 'mm nao encontrado apos a instalacao.' }
    }
    if (!(Has-App 'agent.cmd') -and !(Has-App 'agent.exe')) {
        $env:AGENT_VERSION = '@AGENT_TAG@'
        Install-Part 'agent' 'https://github.com/GabrielMendonca1/agent/releases/download/@AGENT_TAG@/install.ps1' '@AGENT_SHA@'
        if (!(Has-App 'agent.cmd') -and !(Has-App 'agent.exe')) { throw 'Agent nao encontrado. Confira o perfil local.' }
    }
    $desktop = Join-Path $env:LOCALAPPDATA 'Programs\herdr-app\herdr-app.exe'
    if ($mode -eq 'completo' -and !(Test-Path -LiteralPath $desktop -PathType Leaf)) {
        $env:HERDR_RELEASES_URL = "$site/app-releases"
        Install-Part 'desktop' '@DESKTOP@' '@DESKTOP_SHA@'
        if (!(Test-Path -LiteralPath $desktop -PathType Leaf)) { throw 'Confira a instalacao do desktop.' }
    }
    if ($mode -ne 'agente') {
        $state = & mm.exe status --json | ConvertFrom-Json
        if ($LASTEXITCODE -ne 0 -or !$state) { throw 'Verifique o servico com mm status.' }
        if ($null -eq $state.status.signed_in) { throw 'Atualize o mm e repita o assistente.' }
        if ($state.status.signed_in) {
            if ($state.status.site -and $state.status.site -ne $site) { throw 'O mm ja esta conectado a outro site. Sessao preservada; confira mm status.' }
            Write-Host 'Sessao preservada. Confira a conta com mm status.'
        }
        else {
            & mm.exe login --site $site
            if ($LASTEXITCODE -ne 0) { throw "Retome com mm login --site $site" }
        }
        & mm.exe companies
        if ($LASTEXITCODE -ne 0) { throw 'Verifique o acesso com mm status.' }
    }
    Write-Host 'Abra um novo terminal e execute agent. Configure seu provedor de IA no primeiro uso.'
} finally {
    $env:Path = $oldPath
    $env:AGENT_VERSION = $oldVersion
    $env:HERDR_RELEASES_URL = $oldFeed
    Remove-Item -LiteralPath $work -Recurse -Force
}
}
