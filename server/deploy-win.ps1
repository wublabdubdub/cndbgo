# Deploy Caddy as an administrator on the Windows mirror.
#Requires -RunAsAdministrator
[CmdletBinding()]
param(
    [string]$InstallRoot = 'C:\cndbgo',
    [string]$CaddyExe = '',
    [ipaddress]$LanAddress = '127.0.0.1',
    [string]$Domain = 'cndbgo.cn',
    [switch]$UseDomain,
    [ValidateRange(1, 65535)]
    [int]$LanPort = 80,
    [string]$PublicMirror = '',
    [string]$CdnBaseUrl = 'https://dl.cndbgo.cn',
    [switch]$DisableCdn
)
$ErrorActionPreference = 'Stop'
$InstallRoot = [IO.Path]::GetFullPath($InstallRoot)
$WebRoot = Join-Path $InstallRoot 'www'
$AppData = Join-Path $InstallRoot 'appdata'
$ConfigData = Join-Path $InstallRoot 'config'
$Config = Join-Path $InstallRoot 'Caddyfile'
$EnvFile = Join-Path $InstallRoot 'caddy.env'
$ServiceName = 'cndbgo-caddy'
$Utf8 = New-Object System.Text.UTF8Encoding($false)

function Get-MirrorUrl([string]$Value) {
    $Uri = $null
    if ($Value -notmatch '^https?://' -or $Value -match '[''"\s\p{Cc}]' -or
        ![Uri]::TryCreate($Value, [UriKind]::Absolute, [ref]$Uri) -or
        !$Uri.Host -or $Uri.UserInfo -or $Uri.Query -or $Uri.Fragment) {
        throw 'Use an HTTP(S) base URL without credentials, query or fragment.'
    }
    return $Value.TrimEnd('/')
}

$Previous = @{}
if (Test-Path -LiteralPath $EnvFile -PathType Leaf) {
    foreach ($Line in [IO.File]::ReadAllLines($EnvFile, $Utf8)) {
        if ($Line -match '^(CNDBGO_PUBLIC_MIRROR|CNDBGO_CDN)=(.*)$') {
            $Previous[$Matches[1]] = $Matches[2].Trim().Trim([char[]]@('"', "'"))
        }
    }
}

$Site = "http://${LanAddress}:${LanPort}"
$Ports = @($LanPort)
if ($UseDomain) {
    if ($Domain -notmatch '^[a-zA-Z0-9.-]+$') { throw 'Invalid domain name.' }
    $Site = $Domain
    $Ports = @(80, 443)
}
$LiveGet = Join-Path $WebRoot 'get'
$Mirror = $Site
if ($PSBoundParameters.ContainsKey('PublicMirror')) {
    $Mirror = Get-MirrorUrl $PublicMirror
} elseif ($UseDomain) {
    $Mirror = "https://${Domain}"
} elseif ($Previous['CNDBGO_PUBLIC_MIRROR']) {
    $Mirror = Get-MirrorUrl $Previous['CNDBGO_PUBLIC_MIRROR']
} elseif ((Test-Path -LiteralPath $LiveGet -PathType Leaf) -and
          ([IO.File]::ReadAllText($LiveGet, $Utf8) -match "(?m)^\s*local default_mirror='(https://[^']+)'")) {
    $Mirror = Get-MirrorUrl $Matches[1]
}

if ($DisableCdn) {
    $CdnValue = 'off'
} elseif (!$PSBoundParameters.ContainsKey('CdnBaseUrl') -and $Previous['CNDBGO_CDN']) {
    $CdnValue = $Previous['CNDBGO_CDN']
} else {
    $CdnValue = $CdnBaseUrl.TrimEnd('/')
}
if ($CdnValue -and $CdnValue -cne 'off') {
    $CdnValue = Get-MirrorUrl $CdnValue
}

foreach ($Directory in @($InstallRoot, $WebRoot, $AppData, $ConfigData,
                         (Join-Path $WebRoot 'pkgs'), (Join-Path $WebRoot 'dist'),
                         (Join-Path $WebRoot 'images'))) {
    New-Item -ItemType Directory -Force -Path $Directory | Out-Null
}

$Existing = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
if ($CaddyExe) {
    $ResolvedExe = (Resolve-Path -LiteralPath $CaddyExe).Path
    $TargetExe = Join-Path $InstallRoot 'caddy.exe'
    if ($ResolvedExe -ne $TargetExe) {
        if ($Existing -and $Existing.Status -ne 'Stopped') {
            Stop-Service -Name $ServiceName
        }
        Copy-Item -LiteralPath $ResolvedExe -Destination $TargetExe -Force
    }
}
$Exe = Join-Path $InstallRoot 'caddy.exe'
if (!(Test-Path -LiteralPath $Exe -PathType Leaf)) {
    throw 'Use -CaddyExe to specify the official Windows caddy.exe.'
}
$SourceWeb = Join-Path $PSScriptRoot 'www'

# Publish the page, images and static CLI binaries. Update the live media manifest separately.
foreach ($File in @('images\hero-1920.webp', 'images\hero-1200.webp',
                    'images\unpack-1086.webp', 'images\tune-1086.webp',
                    'index.html', 'dist\cndbgo-linux-amd64', 'dist\cndbgo-linux-amd64.sha256',
                    'dist\cndbgo-linux-arm64', 'dist\cndbgo-linux-arm64.sha256')) {
    Copy-Item -LiteralPath (Join-Path $SourceWeb $File) -Destination (Join-Path $WebRoot $File) -Force
}
$Get = [IO.File]::ReadAllText((Join-Path $SourceWeb 'get'), $Utf8)
if (!$Get.Contains('__CNDBGO_DEFAULT_MIRROR__')) { throw 'The bootstrap script is missing the default mirror placeholder.' }
$Get = $Get.Replace('__CNDBGO_DEFAULT_MIRROR__', $Mirror) -replace '\r\n?', "`n"
[IO.File]::WriteAllText($LiveGet, $Get, $Utf8)
$Manifest = Join-Path $WebRoot 'manifest.json'
if (!(Test-Path -LiteralPath $Manifest)) {
    Copy-Item -LiteralPath (Join-Path $SourceWeb 'manifest.json') -Destination $Manifest
}
Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'Caddyfile') -Destination $Config -Force
$EnvContents = @("CNDBGO_SITE=$Site", "CNDBGO_PUBLIC_MIRROR=$Mirror", "CNDBGO_CDN=$CdnValue",
                  "CNDBGO_WWW=$($WebRoot.Replace('\', '/'))",
                  "CNDBGO_STORAGE=$($AppData.Replace('\', '/'))", "XDG_CONFIG_HOME=$($ConfigData.Replace('\', '/'))")
[IO.File]::WriteAllText($EnvFile, ($EnvContents -join "`n") + "`n", $Utf8)
& $Exe validate --config $Config --adapter caddyfile --envfile $EnvFile
if ($LASTEXITCODE -ne 0) { throw 'Caddy configuration validation failed.' }

$ServiceCommand = '"{0}" run --config "{1}" --adapter caddyfile --envfile "{2}"' -f $Exe, $Config, $EnvFile
if (!$Existing) {
    New-Service -Name $ServiceName -DisplayName 'cndbgo mirror' -BinaryPathName $ServiceCommand -StartupType Automatic | Out-Null
} else {
    $Service = Get-CimInstance -ClassName Win32_Service -Filter "Name='$ServiceName'"
    $Result = Invoke-CimMethod -InputObject $Service -MethodName Change -Arguments @{ PathName = $ServiceCommand }
    if ($Result.ReturnValue -ne 0) { throw "Service update failed with Windows error $($Result.ReturnValue)." }
    Set-Service -Name $ServiceName -StartupType Automatic
    if ((Get-Service -Name $ServiceName).Status -ne 'Stopped') { Stop-Service -Name $ServiceName }
}
$RuleName = 'cndbgo-web'
if (Get-NetFirewallRule -Name $RuleName -ErrorAction SilentlyContinue) {
    Remove-NetFirewallRule -Name $RuleName
}
$Rule = @{
    Name = $RuleName
    DisplayName = 'cndbgo HTTP and HTTPS'
    Direction = 'Inbound'
    Action = 'Allow'
    Profile = 'Any'
    Protocol = 'TCP'
    LocalPort = $Ports
}
New-NetFirewallRule @Rule | Out-Null
Start-Service -Name $ServiceName
Write-Host "Mirror running at $Site"
Write-Host "Place the vendor media in $(Join-Path $WebRoot 'pkgs') and update manifest.json before installing."
