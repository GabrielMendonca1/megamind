#Requires -Version 7
# Verifies a Windows release directory produced by installer/windows/build.ps1.
# Read-only: never opens the installer UI, never publishes. Structure checks
# run on any OS with pwsh; Authenticode and the self-check need Windows and
# are mandatory for channel=prod.
#
#   pwsh installer/scripts/verify-windows.ps1 -Dir DIR [-ExpectThumbprint HEX] [-ExpectSite URL]
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$Dir,
    [string]$ExpectThumbprint,
    [string]$ExpectSite
)
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
$root = Split-Path $PSScriptRoot -Parent
function Die($m) { throw "verify-windows: FALHOU: $m" }
$onWindows = ($PSVersionTable.PSEdition -eq 'Desktop') -or $IsWindows

Push-Location $root
try { & go run ./pack check --dir $Dir; if ($LASTEXITCODE) { Die 'manifest/pacote' } } finally { Pop-Location }
$m = Get-Content -Raw -LiteralPath (Join-Path $Dir 'manifest.json') | ConvertFrom-Json
if ($m.platform -ne 'windows-x64') { Die "plataforma $($m.platform)" }
if ($ExpectSite -and $m.site -ne $ExpectSite) { Die "site $($m.site)" }
$exe = Join-Path $Dir $m.package.file
$bytes = [IO.File]::ReadAllBytes($exe)

# PE32+ for AMD64.
$pe = [BitConverter]::ToInt32($bytes, 0x3C)
if ([Text.Encoding]::ASCII.GetString($bytes, $pe, 4) -ne "PE`0`0" -or [BitConverter]::ToUInt16($bytes, $pe + 4) -ne 0x8664) { Die 'não é executável x64' }
# Embedded Win32 manifest must run as the invoking user.
$text = [Text.Encoding]::UTF8.GetString($bytes)
if ($text -notmatch 'level="asInvoker"' -or $text -match 'requireAdministrator|highestAvailable') { Die 'manifesto de execução não é asInvoker' }

# Embedded assistants and manifest (metadata only; no code from the package runs).
# Read the CLI resource table directly: works for an x64 image from any host
# architecture and never loads the assembly for execution.
$peReader = [Reflection.PortableExecutable.PEReader]::new([IO.MemoryStream]::new($bytes))
$md = [Reflection.Metadata.PEReaderExtensions]::GetMetadataReader($peReader)
$resBase = 0
if (-not $peReader.PEHeaders.TryGetDirectoryOffset($peReader.PEHeaders.CorHeader.ResourcesDirectory, [ref]$resBase)) { Die 'sem recursos .NET' }
$resources = @{}
foreach ($h in $md.ManifestResources) {
    $r = $md.GetManifestResource($h)
    $start = $resBase + [int]$r.Offset
    $len = [BitConverter]::ToInt32($bytes, $start)
    $resources[$md.GetString($r.Name)] = [byte[]]$bytes[($start + 4)..($start + 3 + $len)]
}
function Res($name) { if (-not $resources.ContainsKey($name)) { Die "recurso $name ausente" }; return ,$resources[$name] }
if (@($resources.Keys | Where-Object { $_ -notin 'manifest.json', 'ux.json', 'assistants/completo.ps1', 'assistants/terminal.ps1', 'assistants/agente.ps1' }).Count) { Die 'recurso inesperado no executável' }
function Sha($b) { -join ([Security.Cryptography.SHA256]::Create().ComputeHash($b) | ForEach-Object { $_.ToString('x2') }) }
$embedded = [Text.Encoding]::UTF8.GetString((Res 'manifest.json')) | ConvertFrom-Json
if ($embedded.channel -ne $m.channel -or $embedded.site -ne $m.site -or $embedded.version -ne $m.version) { Die 'manifesto embutido difere do de release' }
foreach ($mode in 'completo', 'terminal', 'agente') {
    $want = $m.assistants.$mode.sha256
    if ((Sha (Res "assistants/$mode.ps1")) -ne $want -or $embedded.assistants.$mode.sha256 -ne $want) { Die "assistente $mode difere do manifesto" }
}

if ($onWindows) {
    $p = Start-Process -FilePath $exe -ArgumentList '--verificar-pacote' -Wait -PassThru -WindowStyle Hidden
    if ($p.ExitCode -ne 0) { Die 'autoverificação do pacote' }
}

if ($m.channel -eq 'prod') {
    if (-not $onWindows) { Die 'verificação Authenticode de prod exige Windows' }
    $sig = Get-AuthenticodeSignature -LiteralPath $exe
    if ($sig.Status -ne 'Valid') { Die "assinatura $($sig.Status)" }
    if ($sig.SignerCertificate.Thumbprint -ne $m.signing.thumbprint) { Die 'certificado difere do manifesto' }
    if ($ExpectThumbprint -and $sig.SignerCertificate.Thumbprint -ne $ExpectThumbprint.ToUpperInvariant()) { Die 'certificado inesperado' }
    if (-not $sig.TimeStamperCertificate) { Die 'sem carimbo de tempo' }
} else {
    if ($m.signing.kind -ne 'none') { Die 'dev deveria ser não assinado' }
    Write-Host 'verify-windows: canal dev — sem assinatura, NÃO distribuível (SmartScreen alerta por desenho).'
    if (-not $onWindows) { Write-Host 'verify-windows: autoverificação executável pulada (requer Windows).' }
}
Write-Host "verify-windows: ok $($m.channel) $($m.package.file)"
