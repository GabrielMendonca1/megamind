# Native installer/daemon smoke. Always uses temporary homes and fixture keys.
$ErrorActionPreference = 'Stop'
$node = Split-Path -Parent $PSScriptRoot
$root = Join-Path ([IO.Path]::GetTempPath()) ('mm-smoke-' + [Guid]::NewGuid())
New-Item -ItemType Directory -Path $root | Out-Null
$fixture = $null; $daemon = $null; $login = $null; $mm = $null
$autostart = $env:MM_SMOKE_AUTOSTART -eq '1'
$task = 'Megamind mm'; $label = 'br.com.ogtecnologia.megamind.mm'
$runKey = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run'
# The user Path is saved and restored raw (unexpanded, with its registry type).
$savedUserPath = $null; $savedUserPathKind = $null
function Open-UserEnvironment { [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment') }
if ($IsWindows) {
    $k = Open-UserEnvironment
    try {
        if ($k.GetValueNames() -contains 'Path') {
            $savedUserPath = [string]$k.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            $savedUserPathKind = $k.GetValueKind('Path')
        }
    } finally { $k.Close() }
}
if ($autostart -and $env:GITHUB_ACTIONS -ne 'true') { throw 'Autostart smoke requires a disposable CI runner' }
$autoStarted = $false
function Wait-For([scriptblock]$probe) {
    for ($i=0; $i -lt 150; $i++) { try { $value = & $probe; if ($value) { return $value } } catch {}; Start-Sleep -Milliseconds 100 }
    throw 'Smoke probe timed out.'
}
try {
    $env:GOMODCACHE = (& go env GOMODCACHE)
    $env:GOCACHE = (& go env GOCACHE)
    $env:HOME=$root; $env:USERPROFILE=$root; $env:LOCALAPPDATA=Join-Path $root 'Local'
    $env:MEGAMIND_HOME=Join-Path $root 'state'; $env:MEGAMIND_VAULT='file'
    if ($autostart) { $env:MM_NO_AUTOSTART='0' } else { $env:MM_NO_AUTOSTART='1' };  $env:GOTOOLCHAIN='go1.26.3'; $env:CGO_ENABLED='0'
    $env:MM_SIGNING_KEY=(Join-Path $root 'fixture.key').Replace('\','/');$env:MM_RELEASES_OUT=(Join-Path $root 'releases').Replace('\','/');$env:MM_TAGS='testing'
    & bash (Join-Path $node 'release.sh') --init-key | Set-Content -LiteralPath (Join-Path $root 'fixture.pem') -Encoding Ascii
    if ($LASTEXITCODE) { throw 'Fixture key generation failed' }
    $version='0.0.1-ci'
    & bash (Join-Path $node 'release.sh') $version
    if ($LASTEXITCODE) { throw 'Fixture release build failed' }
    Set-Content -LiteralPath (Join-Path $env:MM_RELEASES_OUT latest) -Value $version -Encoding Ascii
    # A different URL may serve correctly signed bytes for the wrong release.
    $wrongVersion = '0.0.2-ci'
    $wrongDir = Join-Path $env:MM_RELEASES_OUT $wrongVersion
    New-Item -ItemType Directory -Path $wrongDir | Out-Null
    foreach ($artifact in @('SHA256SUMS','SHA256SUMS.sig','mm-darwin-arm64','mm-darwin-amd64','mm-linux-arm64','mm-linux-amd64','mm-windows-amd64.exe','mm-windows-arm64.exe')) {
        Copy-Item -LiteralPath (Join-Path $env:MM_RELEASES_OUT "$version/$artifact") -Destination (Join-Path $wrongDir $artifact)
    }
    $exe = Join-Path $root 'fixture'; if ($IsWindows) { $exe += '.exe' }
    Push-Location $node
    try { & go build -tags testing -o $exe ./cmd/mm-smoke-fixture; if ($LASTEXITCODE) { throw 'Fixture build failed' } } finally { Pop-Location }
    $ca=Join-Path $root 'ca.pem';$endpoint=Join-Path $root 'fixture.json'
    $fixture=Start-Process -FilePath $exe -ArgumentList @(('"'+$env:MM_RELEASES_OUT+'"'),('"'+$ca+'"'),('"'+$endpoint+'"')) -PassThru
    $info=Wait-For { Get-Content -LiteralPath $endpoint -Raw | ConvertFrom-Json }
    $env:MM_BASE_URL=$info.base; $env:MEGAMIND_TEST_CA=$ca; $env:MEGAMIND_DIRECTORY_URL=$info.site
    # Also run this with pwsh on the Mac so the bootstrap policy is checked
    # even without Windows; the Windows matrix adds both native versions.
    $shell = if ($IsWindows -and $env:MM_SMOKE_POWERSHELL) { $env:MM_SMOKE_POWERSHELL } else { 'pwsh' }
    $env:MM_SMOKE_BOOTSTRAP_BASE = $info.base
    $probe = @'
$ErrorActionPreference = 'Stop'
function Invoke-BootstrapProbe($url) {
    & { $r = Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -ErrorAction Stop $url; if ([int]$r.StatusCode -ne 200) { throw 'MM bootstrap requires HTTP 200' }; iex $r.Content }
}
$base = $env:MM_SMOKE_BOOTSTRAP_BASE
if ((Invoke-BootstrapProbe "$base/bootstrap-ok") -cne 'MM_BOOTSTRAP_EXECUTED') {
    throw 'Bootstrap did not execute the HTTP 200 control'
}
$rejected = $false
try {
    Invoke-BootstrapProbe "$base/bootstrap-redirect"
} catch {
    if ($_.Exception.Message -eq 'MM_REDIRECT_SCRIPT_EXECUTED') { throw }
    $rejected = $true
}
if (!$rejected) { throw 'Bootstrap redirect was not rejected' }
if ((Invoke-RestMethod -ErrorAction Stop "$base/bootstrap-counts") -cne '1,0') {
    throw 'Bootstrap did not request the redirect fixture exactly once without following it'
}
'@
    & $shell -NoProfile -Command $probe
    if ($LASTEXITCODE) { throw 'PowerShell bootstrap redirect check failed' }
    function Test-WrongSignedVersion([scriptblock] $install, [string] $message, [string] $target) {
        $env:MM_VERSION = $wrongVersion
        $installLog = Join-Path $root 'wrong-version.log'
        try {
            & $install 2> $installLog
            $code = $LASTEXITCODE
        } finally { Remove-Item Env:MM_VERSION }
        if (!$code -or (Test-Path -LiteralPath $target) -or !(Select-String -LiteralPath $installLog -SimpleMatch $message -Quiet)) {
            throw 'Installer did not reject the signed version mismatch'
        }
    }

    if ($IsWindows) {
        $env:MM_SMOKE_PUBLIC_PEM=(Join-Path $root 'fixture.pem').Replace('\','/')
        $modulus = & bash -c 'openssl rsa -pubin -in "$MM_SMOKE_PUBLIC_PEM" -noout -modulus'
        if ($LASTEXITCODE) { throw 'Public-key conversion failed' }
        $env:MM_TEST_PUBLIC_KEY=Join-Path $root 'modulus'; Set-Content -LiteralPath $env:MM_TEST_PUBLIC_KEY -Value ($modulus -replace '^Modulus=','') -Encoding Ascii
        $installer = Join-Path $PSScriptRoot install.ps1
        $mm=Join-Path $env:LOCALAPPDATA 'Programs\Megamind\mm.exe'
        Test-WrongSignedVersion { & $shell -NoProfile -ExecutionPolicy Bypass -File $installer } 'Versao assinada nao corresponde a versao solicitada.' $mm
        & $shell -NoProfile -ExecutionPolicy Bypass -File $installer
        if ($LASTEXITCODE){throw 'Windows installer failed'}
        # The installer must keep the Path unexpanded and typed REG_EXPAND_SZ.
        $k = Open-UserEnvironment
        try {
            $afterPath = [string]$k.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            if ($k.GetValueKind('Path') -ne [Microsoft.Win32.RegistryValueKind]::ExpandString) { throw 'Installer changed the user Path registry type' }
        } finally { $k.Close() }
        $mmDir = Split-Path -Parent $mm
        $expectedPath = (@("$savedUserPath" -split ';') + $mmDir | Where-Object { $_ }) -join ';'
        if ($afterPath -cne $expectedPath) { throw 'Installer rewrote existing user Path entries' }
        if ($autostart) {
            $principal = (Get-ScheduledTask -TaskName $task).Principal
            $current = [Security.Principal.WindowsIdentity]::GetCurrent()
            $taskUser = $principal.UserId
            if ($principal.RunLevel -eq 'Highest' -or ($taskUser -notin @($current.Name,$current.User.Value,$env:USERNAME))) {throw 'Unexpected scheduled task principal'}
            if (Get-ItemProperty -LiteralPath $runKey -Name $task -ErrorAction SilentlyContinue){throw 'Duplicate Run entry'}
            Start-ScheduledTask -TaskName $task
            $autoStarted=$true
        }
    } else {
        $env:MM_TEST_PUBLIC_KEY=Join-Path $root 'fixture.pem'; $installer=Join-Path $PSScriptRoot install.sh
        $mm=Join-Path $root '.local/bin/mm'
        Test-WrongSignedVersion { & sh $installer } 'Versão assinada não corresponde à versão solicitada.' $mm
        & sh $installer
        $code=$LASTEXITCODE
        if ($autostart) {
            $plist=Join-Path $root "Library/LaunchAgents/$label.plist"
            & plutil -lint $plist
            if ($LASTEXITCODE -or (& /usr/libexec/PlistBuddy -c 'Print :ProgramArguments:0' $plist) -cne $mm -or (& /usr/libexec/PlistBuddy -c 'Print :ProgramArguments:1' $plist) -cne 'daemon' -or (& /usr/libexec/PlistBuddy -c 'Print :Label' $plist) -cne $label) {throw 'Unexpected LaunchAgent plist'}
            if ((& /usr/libexec/PlistBuddy -c 'Print :RunAtLoad' $plist) -cne 'true' -or (& /usr/libexec/PlistBuddy -c 'Print :EnvironmentVariables:PATH' $plist) -notlike '*/usr/bin*' -or (& /usr/libexec/PlistBuddy -c 'Print :EnvironmentVariables:HOME' $plist) -cne $root) {throw 'LaunchAgent lacks RunAtLoad, PATH or HOME'}
            if ($code -eq 75) {Write-Warning 'GUI launchctl bootstrap unavailable; plist verified, starting daemon directly'}
            elseif (!$code) {
                $autoStarted=$true
                # Upgrade over a running, different LaunchAgent: bootout is
                # asynchronous and an immediate bootstrap used to fail (37).
                # Load an old definition that differs (HOME) so the check below
                # tells a real reload from a kickstart of the old job.
                $domain = "gui/$(& id -u)"
                & /usr/libexec/PlistBuddy -c 'Set :EnvironmentVariables:HOME /tmp/mm-old-home' $plist
                & launchctl bootout "$domain/$label" 2>$null
                for ($i = 0; $i -lt 20 -and (& launchctl print "$domain/$label" 2>$null); $i++) { Start-Sleep -Milliseconds 500 }
                & launchctl bootstrap $domain $plist
                if ($LASTEXITCODE) {throw 'Could not load the old LaunchAgent definition'}
                $old = & launchctl print "$domain/$label" 2>$null | Out-String
                if ($old -notmatch [regex]::Escape('HOME => /tmp/mm-old-home')) {throw 'Old LaunchAgent definition not loaded'}
                & sh $installer
                if ($LASTEXITCODE) {throw "Upgrade over a running LaunchAgent failed ($LASTEXITCODE)"}
                # launchd must hold the new definition (with our HOME), not a
                # kickstarted old one.
                $loaded = & launchctl print "gui/$(& id -u)/$label" 2>$null | Out-String
                if ($loaded -notmatch [regex]::Escape("HOME => $root")) {throw 'launchd does not hold the new LaunchAgent definition'}
            }
            else {throw 'Installer failed'}
        } elseif ($code) {throw 'Installer failed'}
    }
    if ((& $mm version) -ne $version) { throw 'Wrong installed version' }
    if (!$autoStarted) { $daemon=Start-Process -FilePath $mm -ArgumentList daemon -PassThru -RedirectStandardError (Join-Path $root 'daemon.log') }
    function Status {
        $api=Get-Content -LiteralPath (Join-Path $env:MEGAMIND_HOME 'mm/api.json') -Raw | ConvertFrom-Json
        Invoke-RestMethod -Uri ($api.url+'/v1/status') -Headers @{Authorization='Bearer '+$api.token}
    }
    $status=Wait-For { Status }; if ($status.features -notcontains 'mcp_v1') { throw 'Daemon did not advertise MCP' }
    $repo=Join-Path $root 'Projects/smoke'; New-Item -ItemType Directory -Path $repo -Force | Out-Null
    & git -C $repo init --quiet; if ($LASTEXITCODE) {throw 'git init failed'}
    & git -C $repo remote add origin https://github.com/example/smoke.git; if ($LASTEXITCODE){throw 'git remote failed'}
    $loginOut=Join-Path $root 'login.log'
    $login=Start-Process -FilePath $mm -ArgumentList @('login','--no-browser') -RedirectStandardOutput $loginOut -RedirectStandardError (Join-Path $root 'login.err') -PassThru
    $null=$login.Handle # PowerShell 5.1 has no ExitCode without it
    $auth=Wait-For { Get-Content $loginOut | Where-Object { $_ -match '^https://127\.0\.0\.1:.*/authorize\?' } | Select-Object -First 1 }
    Invoke-RestMethod -Uri ($info.base+'/authorize') -Method Post -Body $auth | Out-Null
    if (!$login.WaitForExit(30000) -or $login.ExitCode -ne 0) {throw 'mm login failed'}
    $plan = (& $mm onboard --dry-run) | ConvertFrom-Json
    if ($LASTEXITCODE -or $plan.companies[0].matched[0].project_id -ne 'smoke') { throw 'Onboarding did not match the fixture clone' }
    $status = Status
    if ($status.features -notcontains 'account_bound_company_writes_v1') { throw 'Daemon did not advertise account-bound company writes' }
    $env:MEGAMIND_ACCOUNT = $status.account.id
    & $mm map --base $repo
    if ($LASTEXITCODE) { throw 'mm map --base failed' }
    & $mm map smoke $repo
    if ($LASTEXITCODE) { throw 'mm map failed' }
    $companies = (& $mm companies --json) | ConvertFrom-Json
    if (!$companies[0].base_folder -or !$companies[0].projects.smoke) { throw 'CLI did not save company folders' }
    & $mm map --remove smoke
    if ($LASTEXITCODE) { throw 'mm map --remove failed' }
    $companies = (& $mm companies --json) | ConvertFrom-Json
    if ($companies[0].projects.smoke) { throw 'CLI did not remove the project folder' }
    $initialize='{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"1"}}}'
    Push-Location $repo
    try { $answer=($initialize | & $mm mcp --harness codex) | ConvertFrom-Json; if ($LASTEXITCODE -or $answer.result.protocolVersion -ne '2025-06-18'){throw 'MCP initialize failed'} } finally {Pop-Location}
} finally {
    if ($autostart -and $mm -and (Test-Path -LiteralPath $mm)) {
        if ($IsWindows) {
            # Remove the trigger before stopping mm so it cannot restart.
            Unregister-ScheduledTask -TaskName $task -Confirm:$false -ErrorAction SilentlyContinue
            Remove-ItemProperty -LiteralPath $runKey -Name $task -ErrorAction SilentlyContinue
            & $mm stop
        } else { & launchctl bootout "gui/$(& id -u)/$label" 2>$null }
    }
    if ($IsWindows) {
        $k = Open-UserEnvironment
        try {
            if ($null -eq $savedUserPathKind) { $k.DeleteValue('Path', $false) } else { $k.SetValue('Path', $savedUserPath, $savedUserPathKind) }
        } finally { $k.Close() }
    }
    if ($login -and !$login.HasExited) { Stop-Process -Id $login.Id }
    if ($daemon -and !$daemon.HasExited) { & $mm stop; if (!$daemon.WaitForExit(5000)){Stop-Process -Id $daemon.Id} }
    if ($fixture -and !$fixture.HasExited) { Stop-Process -Id $fixture.Id; [void]$fixture.WaitForExit(5000) }
    Remove-Item -LiteralPath $root -Recurse -Force
}
