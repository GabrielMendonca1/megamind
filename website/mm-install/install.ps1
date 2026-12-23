# PowerShell 5.1 and 7; install and start mm as the current user.
& {
$ErrorActionPreference = 'Stop'
$releases = 'https://github.com/GabrielMendonca1/megamind/releases' # MM_RELEASES
# A Megamind server writes its address here in the copy it offers, and points
# $releases at itself when it has the files.
$server = '' # MM_SERVER
$fixture = [bool]$env:MM_BASE_URL
if ($fixture) {
    if ($env:MM_BASE_URL -cnotmatch '\Ahttp://127\.0\.0\.1:[0-9]{1,5}\z') { throw 'MM_BASE_URL serve so para testes: HTTP em 127.0.0.1.' }
    $releases = "$env:MM_BASE_URL/mm"
}
# GitHub answers with redirects to its file host. A Megamind server does not.
if ($releases -cmatch '/releases\z') { $latestUrl="$releases/latest/download/latest"; $files="$releases/download/v"; $redirects=3 }
else { $latestUrl="$releases/latest"; $files="$releases/"; $redirects=0 }
$machine = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
switch ($machine) { AMD64 { $name='mm-windows-amd64.exe' }; ARM64 { $name='mm-windows-arm64.exe' }; default { throw 'Arquitetura nao suportada.' } }
$tmp = Join-Path ([IO.Path]::GetTempPath()) ('mm-install-' + [Guid]::NewGuid())
[void][IO.Directory]::CreateDirectory($tmp)
$stage = $null
try {
    function Fetch([string]$url,[string]$path) {
        for ($hop=0; ; $hop++) {
            if (!$fixture -and $url -cnotmatch '\Ahttps://') { throw 'Redirecionamento inseguro no download.' }
            $request = [Net.WebRequest]::CreateHttp($url)
            $request.AllowAutoRedirect = $false
            $request.Timeout = 120000
            $request.ReadWriteTimeout = 120000
            if ($fixture) { $request.Proxy = $null }
            $response = $request.GetResponse()
            try {
                $status = [int]$response.StatusCode
                if ($status -in 301,302,303,307,308 -and $hop -lt $redirects) {
                    $url = [Uri]::new([Uri]$url, [string]$response.Headers['Location']).AbsoluteUri
                    continue
                }
                if ($status -ne 200) { throw 'Resposta inesperada no download.' }
                if ($response.ContentLength -gt 256MB) { throw 'Download grande demais.' }
                $file = [IO.File]::Create($path)
                try { $response.GetResponseStream().CopyTo($file) } finally { $file.Dispose() }
                return
            } finally { $response.Dispose() }
        }
    }
    $modulusHex = 'A33E80FD261ED9C6B1D3602E06352B87A26D57B6D099364157D9A9594C3B7B9DFE0DEE5C1674A2B4E967D8D8C24BB513DE0D2509863F6282BAF6D400B8E077E47084B6EF00B6531BEE8165CF6767C88242A1C4B12966CB1D0FFEA747A46F41E4B6098168A38084FFA3006A334DC1F4C97235E6BE3A62C36FCA7C7E2EDB3A5F100F1F9206374A312068C0C1E7E26B31C2118BDE34CC9C12DA5F86BBAEA40A3E6AE03481A1098BA50B7267F7389EF3045F358301D0AB9B98AF0D9EA70DF0A2DD015805FAADDF2AB0A8E63AEA66B6B042F58BE127A9541D2360EA97DF71CE365BF3BFEB9F22D4810D353D13DBCC30E681604F863E7796D2601C98D30C5DC955CC50D154873235AA56B478BB473B116C74366F03F4CE5AB65104DBB471BF265DA14072C677D3BB9CD2AAADE115BFF5B7FF910EA9C44AA47819164257BFAEF9B6BB0AACCDBD4B17E29CBEAA688684D4C3AA6B64DD57092992268C59BB57CFB06E4EDDF5F3C3142ACC9300D058251FEA6E3C1C79710D707415E5649E6CA783A978C4D3' # MM_PINNED_MODULUS
    # The fixture override is a public RSA modulus, never a private key.
    if ($fixture -and $env:MM_TEST_PUBLIC_KEY) {
        $modulusHex = [IO.File]::ReadAllText($env:MM_TEST_PUBLIC_KEY).Trim()
    }
    if ($modulusHex -notmatch '\A[0-9a-fA-F]{768}\z') { throw 'Chave publica nao provisionada ou invalida.' }
    $version = $env:MM_VERSION
    if (-not $version) { $latest=Join-Path $tmp latest; Fetch $latestUrl $latest; $version=[IO.File]::ReadAllText($latest).Trim() }
    if ($version -cnotmatch '\Av?[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}(-[A-Za-z0-9][A-Za-z0-9.-]{0,31})?\z') { throw 'Versao invalida.' }
    foreach ($file in @('SHA256SUMS','SHA256SUMS.sig',$name)) { Fetch "$files$version/$file" (Join-Path $tmp $file) }
    $sums = Join-Path $tmp SHA256SUMS
    $params = New-Object Security.Cryptography.RSAParameters
    $modulus = New-Object byte[] 384
    for ($i=0; $i -lt $modulus.Length; $i++) { $modulus[$i]=[Convert]::ToByte($modulusHex.Substring($i*2,2),16) }
    $params.Modulus = $modulus
    $params.Exponent = [byte[]](1,0,1)
    $rsa = [Security.Cryptography.RSA]::Create()
    try {
        $rsa.ImportParameters($params)
        if (-not $rsa.VerifyData([IO.File]::ReadAllBytes($sums),[IO.File]::ReadAllBytes((Join-Path $tmp SHA256SUMS.sig)),[Security.Cryptography.HashAlgorithmName]::SHA256,[Security.Cryptography.RSASignaturePadding]::Pkcs1)) { throw 'Assinatura invalida.' }
    } finally { $rsa.Dispose() }
    $manifest = @(Get-Content -LiteralPath $sums)
    if ($manifest.Count -lt 2 -or $manifest[0] -cne ('version ' + $version)) { throw 'Versao assinada nao corresponde a versao solicitada.' }
    if ($manifest[1] -cne 'channel production' -and !($manifest[1] -ceq 'channel testing' -and $fixture -and $env:MM_TEST_PUBLIC_KEY)) { throw 'Canal invalido ou release de teste nao permitido.' }
    $pattern = '^([0-9a-fA-F]{64})  ' + [regex]::Escape($name) + '$'
    $entries = @(Get-Content -LiteralPath $sums | Where-Object { $_ -match $pattern })
    $binary = Join-Path $tmp $name
    $digest = (Get-FileHash -LiteralPath $binary -Algorithm SHA256).Hash
    if ($entries.Count -ne 1 -or $entries[0].Substring(0,64) -ne $digest) { throw 'Checksum invalido.' }
    $dir = Join-Path $env:LOCALAPPDATA 'Programs\Megamind'
    [void][IO.Directory]::CreateDirectory($dir)
    $mm = Join-Path $dir mm.exe
    if (!(Test-Path -LiteralPath $mm) -or (Get-FileHash -LiteralPath $mm -Algorithm SHA256).Hash -ne $digest) {
        $stage = Join-Path $dir ('.mm-' + [Guid]::NewGuid() + '.exe')
        [IO.File]::Copy($binary,$stage)
        if (Test-Path -LiteralPath $mm) {
            # A live Windows image cannot be replaced. Ask the existing daemon to stop cleanly.
            & $mm stop 2>$null | Out-Null
            if ((Get-FileHash -LiteralPath $stage -Algorithm SHA256).Hash -ne $digest) { throw 'Checksum invalido no arquivo temporario.' }
            [IO.File]::Replace($stage,$mm,(Join-Path $dir mm.previous.exe))
        } else {
            if ((Get-FileHash -LiteralPath $stage -Algorithm SHA256).Hash -ne $digest) { throw 'Checksum invalido no arquivo temporario.' }
            [IO.File]::Move($stage,$mm)
        }
    }
    # The user Path is REG_EXPAND_SZ and may hold %VAR% entries. Read it
    # unexpanded and write it back with the same type: the .NET environment
    # API returns it expanded and stores REG_SZ, which freezes every %VAR%.
    $envKey = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
    if ($null -eq $envKey) { $envKey = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment') }
    try {
        $userPath = [string]$envKey.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        $wantDir = $dir.TrimEnd('\','/')
        $pathParts = @(); $haveMM = $false
        foreach ($part in ($userPath -split ';')) {
            $bare = $part.Trim().Trim('"')
            if ($bare.TrimEnd('\','/') -eq $wantDir -or [Environment]::ExpandEnvironmentVariables($bare).TrimEnd('\','/') -eq $wantDir) {
                if ($haveMM) { continue }
                $haveMM = $true
            }
            if ($part) { $pathParts += $part }
        }
        if (!$haveMM) { $pathParts += $dir }
        $newPath = $pathParts -join ';'
        if ($newPath -cne $userPath) {
            $envKey.SetValue('Path', $newPath, [Microsoft.Win32.RegistryValueKind]::ExpandString)
            $envKey.Flush()
            # Removing a variable that does not exist changes nothing and still
            # broadcasts WM_SETTINGCHANGE, so new terminals see the new Path.
            try { [Environment]::SetEnvironmentVariable('MEGAMIND_PATH_REFRESH', $null, 'User') } catch {}
        }
    } finally { $envKey.Close() }
    if (!(($env:Path -split ';') -contains $dir)) { $env:Path += ";$dir" }
    if ($env:MM_NO_AUTOSTART -ne '1') {
        $launcher = Join-Path $dir daemon.vbs
        # WScript is a GUI host and runs mm hidden; waiting returns mm's exit
        # code to the scheduled task so it can restart the daemon on failure.
        $script = @'
Set shell = CreateObject("WScript.Shell")
Set fs = CreateObject("Scripting.FileSystemObject")
'@
        if ($server) { $script += "`r`n" + 'shell.Environment("Process")("MEGAMIND_DIRECTORY_URL") = "' + $server + '"' }
        if ($fixture -and $env:MM_TEST_PUBLIC_KEY) {
            foreach ($name in @('USERPROFILE','MEGAMIND_HOME','MEGAMIND_TEST_CA','MEGAMIND_DIRECTORY_URL','MEGAMIND_VAULT')) {
                $value = [Environment]::GetEnvironmentVariable($name)
                if ($value -match '[\r\n]') { throw 'Invalid fixture environment' }
                $script += "`r`n" + ('shell.Environment("Process")("{0}") = "{1}"' -f $name, $value.Replace('"','""'))
            }
        }
        $script += "`r`n" + 'WScript.Quit shell.Run(Chr(34) & fs.BuildPath(fs.GetParentFolderName(WScript.ScriptFullName), "mm.exe") & Chr(34) & " daemon", 0, True)'
        Set-Content -LiteralPath $launcher -Value $script -Encoding Unicode
        $wscript = Join-Path $env:WINDIR 'System32\wscript.exe'
        $args = '//B "' + $launcher + '"'
        $task = 'Megamind mm'
        $run = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run'
        $registered = $false
        try {
            $user = [Security.Principal.WindowsIdentity]::GetCurrent().Name
            $action = New-ScheduledTaskAction -Execute $wscript -Argument $args
            $trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
            $principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
            $settings = New-ScheduledTaskSettingsSet -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1) -ExecutionTimeLimit ([TimeSpan]::Zero) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
            Register-ScheduledTask -TaskName $task -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Force | Out-Null
            $registered = $true
        } catch {
            # Do not create a second autostart if a partial task remains.
            if (Get-ScheduledTask -TaskName $task -ErrorAction SilentlyContinue) {
                Unregister-ScheduledTask -TaskName $task -Confirm:$false -ErrorAction Stop
            }
            New-Item -Path $run -Force | Out-Null
            Set-ItemProperty -LiteralPath $run -Name $task -Value ('"' + $wscript + '" ' + $args)
        }
        if ($registered) {
            $runEntry = Get-ItemProperty -LiteralPath $run -Name $task -ErrorAction SilentlyContinue
            if ($null -ne $runEntry) { Remove-ItemProperty -LiteralPath $run -Name $task -ErrorAction Stop }
            try { Start-ScheduledTask -TaskName $task }
            catch { Start-Process -FilePath $wscript -ArgumentList $args }
        } else { Start-Process -FilePath $wscript -ArgumentList $args }
    }
    Write-Host 'Instalado. Abra um novo terminal e execute:'
    Write-Host "  mm login $(if ($server) { $server } else { '<endereco do servidor>' })"
    Write-Host '  mm setup'
    Write-Host '  mm onboard'
} finally {
    if ($stage -and (Test-Path -LiteralPath $stage)) { Remove-Item -LiteralPath $stage -Force }
    Remove-Item -LiteralPath $tmp -Recurse -Force
}
}
