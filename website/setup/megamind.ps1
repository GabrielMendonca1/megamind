# Megamind para Windows x64: assistente tecnico (o instalador nativo e o
# caminho comum). Use um PowerShell normal, sem elevacao e sem alterar a
# politica de execucao. Contrato de saida megamind.setup/1 em
# docs/setup-assistant.md. Variaveis opcionais:
#   MEGAMIND_SETUP_RESULT=<arquivo>   JSON final gravado de forma atomica
#   MEGAMIND_SETUP_CONSENT=migrate-legacy,update-desktop,install-git
#   MEGAMIND_SETUP_CHECK=1            so inspeciona; nada e alterado
#   MEGAMIND_SETUP_UI=native          sem perguntas e sem mm login
#   MEGAMIND_SETUP_EXPECT_ACCOUNT=id  compara com a conta do mm; nunca troca
# A ultima linha do stdout e sempre "MEGAMIND_SETUP_RESULT <json>".
& {
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$site = '@SITE@'
$mode = '@MODE@'
$mmMin = '@MM_MIN@'
$mmSha = '@MM_SHA@'
$mmReleases = '@MM_RELEASES@'
$agentTag = '@AGENT_TAG@'
$agentSha = '@AGENT_SHA@'
$agentRepo = 'GabrielMendonca1/agent'
$desktopUrl = '@DESKTOP_URL@'
$desktopSha = '@DESKTOP_SHA@'
$desktopVersion = '@DESKTOP_VERSION@'
$platform = 'windows-x86_64'
$programs = [IO.Path]::Combine([string]$env:LOCALAPPDATA, 'Programs')
$mmExe = [IO.Path]::Combine($programs, 'Megamind', 'mm.exe')
$agentLauncher = [IO.Path]::Combine([string]$env:USERPROFILE, '.local', 'bin', 'agent.cmd')
$appDir = [IO.Path]::Combine($programs, 'herdr-app')
$appExe = [IO.Path]::Combine($appDir, 'herdr-app.exe')
# Produto anterior (Electron, app.megamind.desktop): outra identidade, nunca removido aqui.
$legacyExe = [IO.Path]::Combine($programs, 'Megamind', 'Megamind.exe')
$legacyAsar = [IO.Path]::Combine($programs, 'Megamind', 'resources', 'app.asar')
$menuLink = [IO.Path]::Combine([string]$env:APPDATA, 'Microsoft', 'Windows', 'Start Menu', 'Programs', 'Megamind.lnk')
$backupRoot = [IO.Path]::Combine([string]$env:LOCALAPPDATA, 'Megamind Setup', 'backup')
$resultFile = if ($env:MEGAMIND_SETUP_RESULT) { $env:MEGAMIND_SETUP_RESULT } else { $env:MEGAMIND_SETUP_STATUS_FILE }
$check = [bool]$env:MEGAMIND_SETUP_CHECK
$expectAccount = [string]$env:MEGAMIND_SETUP_EXPECT_ACCOUNT
$consent = @(([string]$env:MEGAMIND_SETUP_CONSENT -replace 'replace_legacy_app', 'migrate-legacy' -replace 'install_git', 'install-git' -replace '\s', '') -split ',' | Where-Object { $_ })
$hostArgs = [string]::Join(' ', [Environment]::GetCommandLineArgs())
$interactive = $env:MEGAMIND_SETUP_UI -ne 'native' -and [Environment]::UserInteractive -and -not [Console]::IsInputRedirected -and $hostArgs -notmatch '(?i)\s-noni'
$canExit = $env:MEGAMIND_SETUP_UI -eq 'native' -or [Console]::IsInputRedirected -or [bool]$PSCommandPath
$ps = (Get-Process -Id $PID).Path

$Setup = @{ done = $false; work = $null; swapBackup = $null; swapNew = $false; legacyLink = $null; linkBackup = $null }
$Parts = [ordered]@{
    mm = [ordered]@{ state = 'skipped'; version = $null; expected = $mmMin }
    agent = [ordered]@{ state = 'not_checked'; release = $null; expected = $agentTag }
    desktop = [ordered]@{ state = 'skipped'; identity = $null; version = $null; expected = $null; running = $false; shortcut = $null }
}
if ($mode -ne 'agente') { $Parts.mm.state = 'not_checked' }
if ($mode -eq 'completo') { $Parts.desktop.state = 'not_checked'; $Parts.desktop.expected = $desktopVersion }
$Result = [ordered]@{
    schema = 'megamind.setup/1'; mode = $mode; platform = $platform; outcome = 'error'; code = 'internal'; step = 'preflight'
    retryable = $true; next = 'retry'; consent = @(); message = ''; components = $Parts; legacy = $null; backup = $null
    connection = [ordered]@{ state = 'not_checked'; site_match = $null; account_match = $null; outcome = 'not_checked'; companies = 0; enrolled = 0; live = 0; pending = 0; link_required = 0; errors = 0 }
}
$needConsent = New-Object System.Collections.ArrayList

function Finish($outcome, $code, $next, $retryable, $message) {
    $Result.outcome = $outcome; $Result.code = $code; $Result.next = $next; $Result.retryable = [bool]$retryable; $Result.message = $message
    if ($next -eq 'consent') { $Result.consent = @($needConsent) } else { $Result.consent = @() }
    $Setup.done = $true
    throw 'megamind-setup-finished'
}
function Clean($v) { $t = [regex]::Replace([string]$v, '[^A-Za-z0-9._+-]', ''); if ($t.Length -gt 64) { $t = $t.Substring(0, 64) }; return $t }
function Sha256Of($file) {
    $stream = [IO.File]::OpenRead($file)
    try { return -join ([Security.Cryptography.SHA256]::Create().ComputeHash($stream) | ForEach-Object { $_.ToString('x2') }) } finally { $stream.Close() }
}
# Compara versoes x.y.z[-pre]: 0 se A >= B, 1 se menor, 2 se A nao e versao.
function VersionAtLeast($a, $b) {
    $re = '^v?([0-9]{1,9})\.([0-9]{1,9})\.([0-9]{1,9})(-[0-9A-Za-z.-]+)?$'
    $ma = [regex]::Match([string]$a, $re); $mb = [regex]::Match([string]$b, $re)
    if (!$ma.Success -or !$mb.Success) { return 2 }
    for ($i = 1; $i -le 3; $i++) {
        $x = [long]$ma.Groups[$i].Value; $y = [long]$mb.Groups[$i].Value
        if ($x -ne $y) { if ($x -gt $y) { return 0 } else { return 1 } }
    }
    $pa = $ma.Groups[4].Value; $pb = $mb.Groups[4].Value
    if (!$pa) { return 0 }
    if (!$pb) { return 1 }
    if ($pa -ceq $pb) { return 0 }
    $suffix = '^-megamind\.([0-9]{1,9})$'
    $aBuild = [regex]::Match($pa, $suffix); $bBuild = [regex]::Match($pb, $suffix)
    if (!$aBuild.Success -or !$bBuild.Success) { return 2 }
    if ([long]$aBuild.Groups[1].Value -ge [long]$bBuild.Groups[1].Value) { return 0 } else { return 1 }
}
# Identidade de um executavel: nome do produto, versao e maquina do cabecalho PE.
function Get-ExeInfo($exe) {
    $info = @{ name = ''; version = ''; file_version = ''; machine = '' }
    try { $v = [Diagnostics.FileVersionInfo]::GetVersionInfo($exe); $info.name = [string]$v.ProductName; $info.version = [string]$v.ProductVersion; $info.file_version = [string]$v.FileVersion } catch {}
    try {
        $fs = [IO.File]::OpenRead($exe)
        try { $br = New-Object IO.BinaryReader($fs); $fs.Position = 0x3C; $pe = $br.ReadInt32(); $fs.Position = $pe; if ($br.ReadUInt32() -eq 0x4550) { $info.machine = '{0:x4}' -f $br.ReadUInt16() } } finally { $fs.Close() }
    } catch {}
    return $info
}
function Get-ShortcutTarget($link) { return [string](New-Object -ComObject WScript.Shell).CreateShortcut($link).TargetPath }
function Set-Shortcut($link, $target) {
    $s = (New-Object -ComObject WScript.Shell).CreateShortcut($link)
    $s.TargetPath = $target; $s.WorkingDirectory = $env:USERPROFILE; $s.Description = 'Megamind'; $s.Save()
}
function Test-Running($dir) {
    $prefix = $dir.TrimEnd('\', '/') + [IO.Path]::DirectorySeparatorChar
    return [bool](Get-Process -ErrorAction SilentlyContinue | Where-Object { $_.Path -and $_.Path.StartsWith($prefix, [StringComparison]::OrdinalIgnoreCase) } | Select-Object -First 1)
}
# Executa sem terminal e com limite de tempo; devolve codigo e stdout.
function Run-Captured($exe, $arguments, $seconds) {
    $p = New-Object Diagnostics.Process
    $p.StartInfo.FileName = $exe; $p.StartInfo.Arguments = $arguments
    # Com UseShellExecute=false um .cmd nao e executavel nativo. Use o
    # interpretador do sistema somente para o launcher validado do Agent.
    if ([IO.Path]::DirectorySeparatorChar -eq '\' -and $exe -eq $agentLauncher -and $arguments -eq 'overlay-status') {
        $p.StartInfo.FileName = [IO.Path]::Combine([Environment]::SystemDirectory, 'cmd.exe')
        $p.StartInfo.EnvironmentVariables['MM_CHECK_LAUNCHER'] = $exe
        $p.StartInfo.Arguments = '/d /v:off /s /c ""%MM_CHECK_LAUNCHER%" overlay-status"'
    }
    $p.StartInfo.UseShellExecute = $false; $p.StartInfo.RedirectStandardOutput = $true; $p.StartInfo.RedirectStandardError = $true; $p.StartInfo.RedirectStandardInput = $true
    $p.StartInfo.CreateNoWindow = $true
    try { [void]$p.Start() } catch { return @{ code = 127; out = '' } }
    $p.StandardInput.Close()
    $out = $p.StandardOutput.ReadToEndAsync(); $null = $p.StandardError.ReadToEndAsync()
    if (!$p.WaitForExit($seconds * 1000)) { try { $p.Kill() } catch {}; return @{ code = 124; out = '' } }
    $p.WaitForExit()
    return @{ code = $p.ExitCode; out = $out.Result }
}
function Ask($question) {
    if (!$interactive) { return $false }
    try { return (Read-Host "$question [s/N]") -match '^(s|sim)$' } catch { return $false }
}
function Fetch($part, $url, $sha, $ext) {
    $file = [IO.Path]::Combine($Setup.work, "$part.$ext")
    Write-Host "Megamind: baixando $part..."
    & $curl -qfsSL --proto '=https' --proto-redir '=https' --retry 2 --max-time 300 $url -o $file
    if ($LASTEXITCODE -ne 0) { Finish 'error' 'download_failed' 'retry' $true "Falha ao baixar $part. Confira a conexao e execute novamente; nada foi alterado nesta etapa." }
    if ((Sha256Of $file) -ne $sha) { Finish 'error' 'integrity' 'retry' $true "Integridade de $part nao confirmada. Baixe o assistente novamente; nada foi alterado nesta etapa." }
    return $file
}
# Bootstraps oficiais: executados como texto ja verificado em outro processo,
# na forma documentada (irm | iex), sem -File e sem alterar a politica.
function Invoke-Verified($file, $sha, $seconds) {
    $loader = '$ErrorActionPreference=''Stop''; $ProgressPreference=''SilentlyContinue''; $b=[IO.File]::ReadAllBytes($env:MEGAMIND_PART_FILE); $h=-join ([Security.Cryptography.SHA256]::Create().ComputeHash($b) | ForEach-Object { $_.ToString(''x2'') }); if ($h -ne $env:MEGAMIND_PART_SHA) { exit 97 }; $t=[Text.Encoding]::UTF8.GetString($b); if ($t.Length -gt 0 -and $t[0] -eq [char]0xFEFF) { $t=$t.Substring(1) }; & ([ScriptBlock]::Create($t))'
    $encoded = [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($loader))
    $env:MEGAMIND_PART_FILE = $file; $env:MEGAMIND_PART_SHA = $sha
    try {
        $argv = @('-NoProfile', '-OutputFormat', 'Text')
        if (!$interactive) { $argv += '-NonInteractive' }
        $argv += @('-EncodedCommand', $encoded)
        if ($interactive) { & $ps @argv | Out-Host; return $LASTEXITCODE }
        $p = Start-Process -FilePath $ps -ArgumentList $argv -NoNewWindow -PassThru -RedirectStandardInput ([IO.Path]::Combine($Setup.work, 'empty'))
        # Windows PowerShell 5.1 reports a null ExitCode unless the handle is
        # opened while the child runs; a successful install then looks failed.
        try { $null = $p.Handle } catch {}
        if (!$p.WaitForExit($seconds * 1000)) { try { $p.Kill() } catch {}; return 124 }
        $p.WaitForExit()
        return $p.ExitCode
    } finally { Remove-Item Env:MEGAMIND_PART_FILE, Env:MEGAMIND_PART_SHA -ErrorAction SilentlyContinue }
}

function Inspect-MM {
    $Parts.mm.version = $null
    if (!(Test-Path -LiteralPath $mmExe)) { $Parts.mm.state = 'missing'; return }
    if (!(Test-Path -LiteralPath $mmExe -PathType Leaf)) { $Parts.mm.state = 'foreign'; return }
    $info = Get-ExeInfo $mmExe
    $r = Run-Captured $mmExe 'version' 20
    if ($r.code -ne 0) { $Parts.mm.state = 'foreign'; return }
    $version = (([string]$r.out).Trim() -split "`r?`n")[0]
    $Parts.mm.version = Clean $version
    if ($Parts.mm.version -cne $version) { $Parts.mm.state = 'foreign'; return }
    switch (VersionAtLeast $Parts.mm.version $mmMin) { 0 { $Parts.mm.state = 'current' } 1 { $Parts.mm.state = 'outdated' } default { $Parts.mm.state = 'foreign'; return } }
    # O mm oficial para este Windows e x64 (0x8664); outro binario e reinstalado.
    if ($info.machine -and $info.machine -ne '8664') { $Parts.mm.state = 'outdated' }
}
function Test-AgentLauncher($file) {
    if (!(Test-Path -LiteralPath $file -PathType Leaf)) { return $false }
    if ((Get-Item -LiteralPath $file).Length -ge 65536) { return $false }
    $text = [IO.File]::ReadAllText($file)
    return $text.Contains('agent-update.mjs') -and $text.Contains('OVERLAY_REPO')
}
function Inspect-Agent {
    $Parts.agent.release = $null
    if (!(Test-Path -LiteralPath $agentLauncher)) { $Parts.agent.state = 'missing'; return }
    # Outro programa chamado agent nao e executado nem trocado.
    if (!(Test-AgentLauncher $agentLauncher)) { $Parts.agent.state = 'foreign'; return }
    $r = Run-Captured $agentLauncher 'overlay-status' 60
    if ($r.code -ne 0) { $Parts.agent.state = 'foreign'; return }
    $m = [regex]::Match([string]$r.out, '(?m)^Release: (\S+) \(assetId [^,]+, repo ([^)\r\n]+)\)')
    if (!$m.Success) { $Parts.agent.state = 'foreign'; return }
    $Parts.agent.release = Clean $m.Groups[1].Value
    if ($m.Groups[2].Value -ne $agentRepo) { $Parts.agent.state = 'foreign' }
    else {
        switch (VersionAtLeast $m.Groups[1].Value $agentTag) {
            0 { $Parts.agent.state = 'current' }
            1 { $Parts.agent.state = 'outdated' }
            default { $Parts.agent.state = 'foreign' }
        }
    }
}
function Inspect-Desktop {
    $Parts.desktop.identity = $null; $Parts.desktop.version = $null; $Parts.desktop.running = $false
    if (Test-Path -LiteralPath $legacyExe -PathType Leaf) {
        if (Test-Path -LiteralPath $legacyAsar -PathType Leaf) {
            $li = Get-ExeInfo $legacyExe
            $v = if ($li.version) { $li.version } else { $li.file_version }
            if (!$Result.legacy) { $Result.legacy = [ordered]@{ identity = 'app.megamind.desktop'; version = $(if ($v) { Clean $v } else { $null }); state = 'kept' } }
        }
    }
    if (!(Test-Path -LiteralPath $appDir)) { $Parts.desktop.state = 'missing' }
    elseif (!(Test-Path -LiteralPath $appExe -PathType Leaf)) {
        # Pasta sem o executavel: so e nossa se tiver o desinstalador do Megamind.
        if (Test-Path -LiteralPath ([IO.Path]::Combine($appDir, 'uninstall.ps1')) -PathType Leaf) { $Parts.desktop.state = 'damaged'; $Parts.desktop.identity = 'herdr-app' } else { $Parts.desktop.state = 'foreign' }
    } else {
        $info = Get-ExeInfo $appExe
        if ($info.name -ne 'herdr-app') { $Parts.desktop.state = 'foreign'; $Parts.desktop.identity = $(if ($info.name) { Clean $info.name } else { $null }) }
        else {
            $Parts.desktop.identity = 'herdr-app'
            $version = if ($info.version) { $info.version } else { $info.file_version }
            $Parts.desktop.version = Clean $version
            switch (VersionAtLeast $version $desktopVersion) {
                0 {
                    if ($info.machine -eq '8664') { $Parts.desktop.state = 'current' }
                    elseif ($version -eq $desktopVersion) { $Parts.desktop.state = 'damaged' }
                    else { $Parts.desktop.state = 'foreign' }
                }
                1 { $Parts.desktop.state = 'outdated' }
                default { $Parts.desktop.state = 'foreign' }
            }
        }
    }
    if ($Parts.desktop.state -ne 'missing' -and $Parts.desktop.state -ne 'foreign') { $Parts.desktop.running = Test-Running $appDir }
    $Setup.legacyLink = $false
    if (!(Test-Path -LiteralPath $menuLink)) { $Parts.desktop.shortcut = 'missing' }
    else {
        $t = ''
        try { $t = Get-ShortcutTarget $menuLink } catch {}
        if ($t -and [string]::Equals($t, $appExe, [StringComparison]::OrdinalIgnoreCase)) { $Parts.desktop.shortcut = 'ok' }
        elseif ($t -and [string]::Equals($t, $legacyExe, [StringComparison]::OrdinalIgnoreCase)) { $Parts.desktop.shortcut = 'legacy'; $Setup.legacyLink = $true }
        else { $Parts.desktop.shortcut = 'foreign' }
    }
}
function Install-Desktop {
    $Result.step = 'desktop'
    $pkg = Fetch 'desktop' $desktopUrl $desktopSha 'tar.gz'
    # Preparado ao lado do destino (mesmo volume) e validado antes da troca.
    New-Item -ItemType Directory -Force -Path $programs | Out-Null
    $stage = [IO.Path]::Combine($programs, '.herdr-app.setup-' + [guid]::NewGuid().ToString('N'))
    $Setup.stage = $stage
    New-Item -ItemType Directory -Path $stage | Out-Null
    & $tar -xzf $pkg -C $stage
    if ($LASTEXITCODE -ne 0) { Finish 'error' 'integrity' 'retry' $true 'O pacote do Megamind esta incompleto. Execute novamente.' }
    $entries = @(Get-ChildItem -LiteralPath $stage -Force)
    $newDir = [IO.Path]::Combine($stage, 'herdr-app')
    $newExe = [IO.Path]::Combine($newDir, 'herdr-app.exe')
    if ($entries.Count -ne 1 -or $entries[0].Name -ne 'herdr-app' -or !(Test-Path -LiteralPath $newExe -PathType Leaf)) { Finish 'error' 'verify_failed' 'none' $false 'O pacote nao contem so o Megamind esperado. Nada foi alterado.' }
    $info = Get-ExeInfo $newExe
    if ($info.name -ne 'herdr-app' -or $info.machine -ne '8664' -or ($info.version -ne $desktopVersion -and $info.file_version -ne $desktopVersion)) { Finish 'error' 'verify_failed' 'none' $false 'O pacote baixado nao corresponde ao manifesto (identidade, versao ou arquitetura). Nada foi alterado.' }
    $before = "$($Parts.desktop.state)|$($Parts.desktop.version)|$($Result.legacy.version)"
    Inspect-Desktop
    if ($before -ne "$($Parts.desktop.state)|$($Parts.desktop.version)|$($Result.legacy.version)") { Finish 'error' 'verify_failed' 'retry' $true 'O aplicativo mudou durante a instalacao. Verifique novamente.' }
    if ($Parts.desktop.running) { Finish 'action_required' 'app_running' 'close_app' $false 'Feche o Megamind e execute novamente. Nada foi alterado.' }
    $was = $Parts.desktop.state
    if (Test-Path -LiteralPath $appDir) {
        $dir = [IO.Path]::Combine($backupRoot, (Get-Date -Format 'yyyyMMdd-HHmmss') + '-' + $PID)
        New-Item -ItemType Directory -Force -Path $dir | Out-Null
        $Setup.swapBackup = [IO.Path]::Combine($dir, 'herdr-app.previous')
        Move-Item -LiteralPath $appDir -Destination $Setup.swapBackup
        $Result.backup = [ordered]@{ path = $Setup.swapBackup }
    }
    $Setup.swapNew = $true
    Move-Item -LiteralPath $newDir -Destination $appDir
    $info = Get-ExeInfo $appExe
    if ($info.name -ne 'herdr-app' -or ($info.version -ne $desktopVersion -and $info.file_version -ne $desktopVersion)) { Finish 'error' 'verify_failed' 'retry' $true 'A instalacao nao pode ser confirmada. A versao anterior foi mantida.' }
    $Setup.swapBackup = $null; $Setup.swapNew = $false
    $Parts.desktop.identity = 'herdr-app'; $Parts.desktop.version = $desktopVersion; $Parts.desktop.running = $false
    $Parts.desktop.state = $(if ($was -eq 'missing') { 'installed' } else { 'updated' })
}
# Atalho do Menu Iniciar: criado se ausente; o do produto anterior so e trocado
# com consentimento, guardando uma copia; atalho desconhecido e preservado.
function Update-Shortcut {
    if ($Parts.desktop.shortcut -eq 'ok' -or $Parts.desktop.shortcut -eq 'foreign') { return }
    try {
        if ($Parts.desktop.shortcut -eq 'legacy') {
            $dir = if ($Result.backup) { Split-Path -Parent $Result.backup.path } else { [IO.Path]::Combine($backupRoot, (Get-Date -Format 'yyyyMMdd-HHmmss') + '-' + $PID) }
            New-Item -ItemType Directory -Force -Path $dir | Out-Null
            Copy-Item -LiteralPath $menuLink -Destination ([IO.Path]::Combine($dir, 'Megamind.lnk.previous'))
            if (!$Result.backup) { $Result.backup = [ordered]@{ path = $dir } }
        } else {
            New-Item -ItemType Directory -Force -Path (Split-Path -Parent $menuLink) | Out-Null
        }
        Set-Shortcut $menuLink $appExe
        $Parts.desktop.shortcut = 'ok'
    } catch { $Parts.desktop.shortcut = 'failed' }
}
function Restore-Previous {
    if ($Setup.swapBackup -and (Test-Path -LiteralPath $Setup.swapBackup)) {
        try {
            if ($Setup.swapNew -and (Test-Path -LiteralPath $appDir)) { Move-Item -LiteralPath $appDir -Destination ([IO.Path]::Combine($Setup.work, 'failed-app')) }
            if (!(Test-Path -LiteralPath $appDir)) { Move-Item -LiteralPath $Setup.swapBackup -Destination $appDir; $Result.backup = $null; $Setup.swapBackup = $null }
        } catch {}
    } elseif ($Setup.swapNew -and (Test-Path -LiteralPath $appDir)) {
        try { Move-Item -LiteralPath $appDir -Destination ([IO.Path]::Combine($Setup.work, 'failed-app')) } catch {}
    }
}
# Le mm status --json e mm companies --json. Devolve $false se nao ha sessao.
function Read-Connection {
    $Result.step = 'login'
    $r = Run-Captured $mmExe 'status --json' 30
    if ($r.code -ne 0) { Finish 'error' 'mm_status_failed' 'retry' $true 'Nao foi possivel ler o estado do mm. Abra o Megamind ou execute novamente.' }
    try { $statusDoc = [string]$r.out | ConvertFrom-Json; $st = $statusDoc.status } catch { $st = $null }
    if (!$st -or $st.signed_in -isnot [bool]) { Finish 'error' 'mm_outdated' 'none' $false 'Esta versao do mm nao informa o estado esperado. Atualize o mm.' }
    $Conn = $Result.connection
    if (!$st.signed_in) { $Conn.state = 'signed_out'; $Conn.outcome = 'not_checked'; return $false }
    $Conn.state = 'signed_in'
    if (([string]$st.site).TrimEnd('/') -ne $site) { $Conn.site_match = $false; $Conn.outcome = 'site_mismatch'; return $true }
    $Conn.site_match = $true
    if ($expectAccount) {
        $id = if ($st.account) { [string]$st.account.id } else { '' }
        if ($id -ne $expectAccount) { $Conn.account_match = $false; $Conn.outcome = 'account_mismatch'; return $true }
        $Conn.account_match = $true
    }
    $Result.step = 'companies'
    $r = Run-Captured $mmExe 'companies --json' 30
    if ($r.code -ne 0) { Finish 'error' 'companies_failed' 'retry' $true 'Nao foi possivel ler as empresas no mm. Sua sessao foi preservada; execute novamente.' }
    try { $list = ConvertFrom-Json ([string]$r.out) } catch { Finish 'error' 'mm_outdated' 'none' $false 'Esta versao do mm nao lista empresas no formato esperado. Atualize o mm.' }
    # Como mm doctor: conectado = computador registrado (enrolled) e stream
    # "sse" com o mm rodando; registrado sem stream ativo ainda nao e conexao.
    $up = $statusDoc.daemon -is [bool] -and $statusDoc.daemon
    $streams = $st.streams
    $n = 0; $e = 0; $v = 0; $p = 0; $k = 0; $x = 0
    foreach ($c in @($list)) {
        if ($null -eq $c -or $c.slug -eq 'lumen' -or $c.scope -or $c.expires_at) { continue }
        $n++
        $d = [string]$c.directory_state
        $m = [string]$c.stream
        if (!$m -and $streams) { $m = [string]$streams.($c.slug) }
        $registered = $c.enrolled -is [bool] -and $c.enrolled
        if ($registered) { $e++ }
        if ($d -eq 'link_required') { $k++; continue }
        if ($d -eq 'failed' -or $d -eq 'error') { $x++; continue }
        if ($registered) {
            if ($up -and $m -eq 'sse') { $v++ } elseif ($up -and $m -eq 'denied') { $x++ }
            continue
        }
        if ($d -ne 'pending' -and $c.sync_error) { $x++ } else { $p++ }
    }
    $Conn.companies = $n; $Conn.enrolled = $e; $Conn.live = $v; $Conn.pending = $p; $Conn.link_required = $k; $Conn.errors = $x
    if ($n -eq 0) { $Conn.outcome = 'personal' }
    elseif ($v -eq $n) { $Conn.outcome = 'connected' }
    elseif ($v -gt 0) { $Conn.outcome = 'partial' }
    elseif ($k -gt 0) { $Conn.outcome = 'link_required' }
    elseif ($x -gt 0) { $Conn.outcome = 'error' }
    elseif ($e -gt 0) { $Conn.outcome = 'registered' }
    else { $Conn.outcome = 'pending' }
    return $true
}
function Conclude {
    switch ($Result.connection.outcome) {
        'connected' { Finish 'ready' 'ready' 'open_app' $false 'Megamind conectado. Abra o Megamind para trabalhar com sua equipe.' }
        'partial' { Finish 'ready' 'partial' 'open_app' $false 'Megamind conectado a parte das empresas. As demais aparecem quando o acesso e a conexao forem confirmados.' }
        'personal' { Finish 'personal' 'no_org' 'open_app' $false 'Conta pronta para uso pessoal. Nenhuma empresa ainda: aceite um convite para trabalhar em equipe.' }
        'registered' { Finish 'pending' 'registered' 'wait_sync' $true 'Registro deste computador confirmado na empresa. A conexao ainda nao esta ativa; abra o Megamind e confira novamente em instantes.' }
        'pending' { Finish 'pending' 'sync_pending' 'wait_sync' $true 'Conta conectada. Aguardando a confirmacao da empresa; confira novamente em instantes.' }
        'link_required' { Finish 'pending' 'link_required' 'contact_admin' $false 'Seu perfil anterior precisa ser vinculado pelo responsavel da empresa. Sua sessao foi preservada.' }
        'error' { Finish 'error' 'company_sync_error' 'retry' $true 'A sincronizacao com a empresa falhou. Sua sessao foi preservada; tente novamente.' }
        'site_mismatch' { Finish 'action_required' 'site_mismatch' 'switch_account' $false 'O mm esta conectado a outro site. A sessao atual foi preservada; troque de conta so se quiser.' }
        'account_mismatch' { Finish 'action_required' 'account_mismatch' 'switch_account' $false 'O mm esta conectado a outra conta. A sessao atual foi preservada; troque de conta so se quiser.' }
    }
    Finish 'error' 'internal' 'retry' $true 'Estado de conexao desconhecido.'
}

try {
    # --- Pre-requisitos (nada e alterado) ---
    $arch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
    if ($env:OS -ne 'Windows_NT' -or $arch -ne 'AMD64' -or [string]$env:PROCESSOR_IDENTIFIER -match '^ARM') { Finish 'unsupported' 'unsupported_platform' 'manual' $false 'Use este assistente no Windows x64.' }
    # <elevation-check>
    $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
    if ((New-Object Security.Principal.WindowsPrincipal($identity)).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { Finish 'unsupported' 'elevated' 'manual' $false 'Reabra o PowerShell como usuario normal, sem administrador.' }
    # </elevation-check>
    if ($mode -ne 'completo' -and $mode -ne 'terminal' -and $mode -ne 'agente') { Finish 'error' 'internal' 'none' $false 'Assistente invalido. Baixe novamente.' }
    if (!$env:LOCALAPPDATA -or !$env:USERPROFILE -or !$env:APPDATA) { Finish 'error' 'missing_tools' 'manual' $false 'Perfil do Windows incompleto (LOCALAPPDATA, APPDATA ou USERPROFILE).' }
    $curl = (Get-Command curl.exe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source
    $systemTar = if ($env:SystemRoot) { [IO.Path]::Combine($env:SystemRoot, 'System32', 'tar.exe') } else { '' }
    $tar = if ($systemTar -and (Test-Path -LiteralPath $systemTar)) { $systemTar } else { (Get-Command tar.exe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source }
    if (!$curl -or !$tar) { Finish 'error' 'missing_tools' 'manual' $false 'O Windows precisa de curl.exe e tar.exe (Windows 10 1803 ou mais novo).' }
    $Setup.work = [IO.Path]::Combine([IO.Path]::GetTempPath(), 'megamind-' + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $Setup.work | Out-Null
    [IO.File]::WriteAllText([IO.Path]::Combine($Setup.work, 'empty'), '')

    # --- Inspecao ---
    if ($mode -ne 'agente') { Inspect-MM }
    Inspect-Agent
    if ($mode -eq 'completo') { Inspect-Desktop }
    $git = [bool](Get-Command git.exe -CommandType Application -ErrorAction SilentlyContinue)

    if ($Parts.mm.state -eq 'foreign') { $Result.step = 'mm'; Finish 'action_required' 'foreign_mm' 'manual' $false 'Ha um mm nao reconhecido em Programs\Megamind. Ele foi preservado; revise-o antes de continuar.' }
    if ($Parts.agent.state -eq 'foreign') { $Result.step = 'agent'; Finish 'action_required' 'foreign_agent' 'manual' $false 'Ha um Agent nao reconhecido ou instalado localmente em .local\bin. Ele foi preservado; revise-o antes de continuar.' }
    if ($mode -eq 'completo') {
        $Result.step = 'desktop'
        if ($Parts.desktop.state -eq 'foreign') { Finish 'action_required' 'foreign_app' 'manual' $false 'Ha outro programa em Programs\herdr-app. Ele foi preservado; mova-o voce mesmo para continuar.' }
        if ($Parts.desktop.state -ne 'current' -and $Parts.desktop.running) { Finish 'action_required' 'app_running' 'close_app' $false 'Feche o Megamind para continuar. Nada foi alterado.' }
        if ($Result.legacy -and ($Parts.desktop.state -ne 'current' -or $Setup.legacyLink)) { [void]$needConsent.Add('migrate-legacy') }
        if ($Parts.desktop.state -eq 'outdated') { [void]$needConsent.Add('update-desktop') }
    }
    if (!$git) {
        $Result.step = 'git'
        if (!(Get-Command winget.exe -CommandType Application -ErrorAction SilentlyContinue)) { Finish 'action_required' 'git_required' 'manual' $false 'O Agent precisa do Git for Windows. Instale-o pelo site oficial e execute novamente.' }
        [void]$needConsent.Add('install-git')
    }
    $missing = New-Object System.Collections.ArrayList
    foreach ($token in @($needConsent)) {
        if ($consent -contains $token) { continue }
        if ($check) { [void]$missing.Add($token); continue }
        $ok = switch ($token) {
            'migrate-legacy' { Ask "Encontramos o Megamind anterior ($($Result.legacy.identity) $($Result.legacy.version)). Instalar o Megamind atual e manter o anterior (nada e apagado)?" }
            'update-desktop' { Ask "Atualizar o Megamind $($Parts.desktop.version) para $desktopVersion, guardando a versao atual em backup?" }
            'install-git' { Ask 'Instalar o Git for Windows pelo WinGet?' }
        }
        if (!$ok) { [void]$missing.Add($token) }
    }
    if ($missing.Count -gt 0) {
        $needConsent = $missing
        Finish 'action_required' 'consent_required' 'consent' $false 'E preciso autorizar a alteracao indicada. Nada foi alterado.'
    }
    if ($check) {
        foreach ($partState in @($Parts.mm.state, $Parts.agent.state, $Parts.desktop.state)) {
            if ($partState -eq 'missing' -or $partState -eq 'outdated' -or $partState -eq 'damaged') { $Result.step = 'preflight'; Finish 'action_required' 'install_required' 'install' $false 'Ha componentes para instalar ou atualizar. Nada foi alterado.' }
        }
    }

    # --- Instalacao: so o necessario ---
    if (!$check) {
        if (!$git) {
            $Result.step = 'git'
            $argv = @('install', '--id', 'Git.Git', '--exact', '--source', 'winget')
            if (!$interactive) { $argv += @('--accept-source-agreements', '--accept-package-agreements', '--disable-interactivity') }
            & winget.exe @argv | Out-Host
            if ($LASTEXITCODE -ne 0) { Finish 'error' 'install_failed' 'retry' $true 'Falha ao instalar o Git for Windows.' }
            $gitDirs = @([IO.Path]::Combine([string]$env:ProgramFiles, 'Git', 'cmd'), [IO.Path]::Combine($programs, 'Git', 'cmd'))
            [Environment]::SetEnvironmentVariable('Path', ([Environment]::GetEnvironmentVariable('Path', 'Process') + ';' + ($gitDirs -join ';')), 'Process')
            if (!(Get-Command git.exe -CommandType Application -ErrorAction SilentlyContinue)) { Finish 'action_required' 'git_required' 'manual' $false 'Git instalado, mas ainda nao reconhecido. Reabra o terminal e execute novamente.' }
        }
        if ($Parts.mm.state -eq 'missing' -or $Parts.mm.state -eq 'outdated') {
            $Result.step = 'mm'; $was = $Parts.mm.state
            # Resolva latest uma vez e exija manifesto assinado da versao
            # escolhida. Nem rollback do feed nem MM_VERSION devem rebaixar o mm.
            $latest = [IO.Path]::Combine($Setup.work, 'latest.txt')
            & $curl -qfsSL --proto '=https' --proto-redir '=https' --retry 2 --max-time 120 --max-filesize 128 "$mmReleases/latest/download/latest" -o $latest
            if ($LASTEXITCODE -ne 0) { Finish 'error' 'download_failed' 'retry' $true 'Nao foi possivel consultar a versao do mm.' }
            $candidate = [IO.File]::ReadAllText($latest).Trim()
            if ((VersionAtLeast $candidate $mmMin) -ne 0) { Finish 'error' 'mm_outdated' 'retry' $true "A versao publicada do mm nao atende ao minimo $mmMin." }
            $file = Fetch 'mm' "$site/baixar/mm/install.ps1" $mmSha 'ps1'
            Inspect-MM
            if ($Parts.mm.state -ne $was -or ($was -eq 'outdated' -and (VersionAtLeast $candidate $Parts.mm.version) -ne 0)) {
                Finish 'error' 'verify_failed' 'retry' $true 'O mm mudou ou e mais recente que o pacote disponivel. A instalacao foi preservada.'
            }
            $oldVersion = $env:MM_VERSION
            $env:MM_VERSION = $candidate
            try { $rc = Invoke-Verified $file $mmSha 600 } finally { $env:MM_VERSION = $oldVersion }
            if ($rc -ne 0) { Finish 'error' 'install_failed' 'retry' $true 'Falha ao instalar o mm. A versao anterior, se havia, foi mantida.' }
            Inspect-MM
            if ($Parts.mm.state -ne 'current') { $Parts.mm.state = 'failed'; Finish 'error' 'mm_outdated' 'retry' $true "O mm instalado nao atende a versao minima $mmMin." }
            $Parts.mm.state = $(if ($was -eq 'missing') { 'installed' } else { 'updated' })
        }
        if ($Parts.agent.state -eq 'missing' -or $Parts.agent.state -eq 'outdated') {
            $Result.step = 'agent'; $was = $Parts.agent.state
            $file = Fetch 'agent' "https://github.com/$agentRepo/releases/download/$agentTag/install.ps1" $agentSha 'ps1'
            Inspect-Agent
            if ($Parts.agent.state -ne $was) { Finish 'error' 'verify_failed' 'retry' $true 'O Agent mudou durante a instalacao. Verifique novamente.' }
            $oldVersion = $env:AGENT_VERSION
            $env:AGENT_VERSION = $agentTag
            try { $rc = Invoke-Verified $file $agentSha 1800 } finally { $env:AGENT_VERSION = $oldVersion }
            if ($rc -ne 0) { Finish 'error' 'install_failed' 'retry' $true 'Falha ao instalar o Agent. A instalacao anterior, se havia, foi preservada.' }
            Inspect-Agent
            if ($Parts.agent.state -ne 'current') { $Parts.agent.state = 'failed'; Finish 'error' 'verify_failed' 'retry' $true "A release $agentTag do Agent nao foi confirmada apos a instalacao." }
            $Parts.agent.state = $(if ($was -eq 'missing') { 'installed' } else { 'updated' })
        }
        if ($mode -eq 'completo') {
            if ($Parts.desktop.state -ne 'current') { Install-Desktop }
            Update-Shortcut
        }
    }

    # --- Conexao: lida no mm; so a pessoa troca de conta ---
    if ($mode -eq 'agente') {
        if ($check) { Finish 'installed' 'installed' 'none' $false 'Agent ja instalado e conferido.' }
        Finish 'installed' 'installed' 'none' $false 'Agent instalado. Abra um novo terminal e execute agent; configure seu provedor de IA no primeiro uso.'
    }
    if (!(Read-Connection)) {
        if (!$check -and $interactive) {
            Write-Host 'Megamind: entre na sua conta no navegador que vai abrir.'
            & $mmExe login --site $site
            if ($LASTEXITCODE -ne 0) { $Result.connection.state = 'login_failed'; Finish 'action_required' 'login_failed' 'login' $true 'A entrada nao foi concluida. Execute novamente quando quiser entrar.' }
            if (!(Read-Connection)) { $Result.connection.state = 'login_failed'; Finish 'action_required' 'login_failed' 'login' $true 'Nao foi possivel confirmar a entrada. Execute novamente.' }
            for ($i = 0; $i -lt 4 -and $Result.connection.outcome -eq 'pending'; $i++) { Start-Sleep -Seconds 5; if (!(Read-Connection)) { break } }
        } else {
            Finish 'action_required' 'login_required' 'login' $false 'Instalacao conferida. Falta entrar na sua conta Megamind.'
        }
    }
    Conclude
} catch {
    if (!$Setup.done) {
        [Console]::Error.WriteLine('Megamind: erro inesperado: ' + $_.Exception.Message)
        Restore-Previous
        $Result.outcome = 'error'; $Result.code = 'internal'; $Result.next = 'retry'; $Result.retryable = $true; $Result.consent = @()
        $Result.message = 'O assistente foi interrompido. Nada foi apagado; execute novamente.'
    } elseif ($Result.outcome -eq 'error') {
        Restore-Previous
    }
} finally {
    if ($Setup.stage -and (Test-Path -LiteralPath $Setup.stage)) { Remove-Item -LiteralPath $Setup.stage -Recurse -Force -ErrorAction SilentlyContinue }
    if ($Setup.work -and (Test-Path -LiteralPath $Setup.work)) { Remove-Item -LiteralPath $Setup.work -Recurse -Force -ErrorAction SilentlyContinue }
}
$rc = switch ($Result.outcome) { 'ready' { 0 } 'personal' { 0 } 'installed' { 0 } 'action_required' { 3 } 'pending' { 4 } 'unsupported' { 2 } default { 1 } }
$json = ConvertTo-Json -InputObject $Result -Depth 6 -Compress
if ($resultFile) {
    try { $tmp = "$resultFile.$PID.tmp"; [IO.File]::WriteAllText($tmp, $json + "`n"); Move-Item -LiteralPath $tmp -Destination $resultFile -Force } catch {}
}
if ($rc -eq 0) { Write-Host "Megamind: $($Result.message)" } else { [Console]::Error.WriteLine("Megamind: $($Result.message)") }
[Console]::Out.WriteLine("MEGAMIND_SETUP_RESULT $json")
if ($canExit) { exit $rc }
$global:LASTEXITCODE = $rc
}
