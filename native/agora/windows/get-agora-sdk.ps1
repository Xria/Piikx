[CmdletBinding()]
param([string]$Sdk)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

$pin = Get-Content -Raw -LiteralPath (Join-Path $PSScriptRoot 'agora-dependencies.json') | ConvertFrom-Json
$repositoryRoot = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '..\..\..'))
$cache = Join-Path $repositoryRoot 'build\agora-native-sdk'
$extract = Join-Path $cache 'x'

function Get-SdkLayout([string]$root) {
    $include = Join-Path $root 'high_level_api\include'
    $bin = Join-Path $root 'x86_64'
    $importLib = Join-Path $bin 'agora_rtc_sdk.dll.lib'
    foreach ($name in @('IAgoraRtcEngine.h', 'IAgoraMediaEngine.h', 'AgoraBase.h', 'AgoraMediaBase.h', 'IAgoraLog.h')) {
        if (!(Test-Path -LiteralPath (Join-Path $include $name) -PathType Leaf)) { return }
    }
    foreach ($name in $pin.requiredDlls) {
        if (!(Test-Path -LiteralPath (Join-Path $bin $name) -PathType Leaf)) { return }
    }
    if (!(Test-Path -LiteralPath $importLib -PathType Leaf)) { return }
    return @{
        Sdk = $root
        Include = $include
        VendorBin = $bin
        ImportLib = $importLib
        RequiredDlls = $pin.requiredDlls
        Version = $pin.version
    }
}

if ($Sdk) {
    $layout = Get-SdkLayout (Resolve-Path -LiteralPath $Sdk).Path
    if (!$layout) { throw 'The Agora SDK override is missing required headers or x64 libraries.' }
    return $layout
}

$archive = Join-Path $cache ('Agora_Native_SDK_for_Windows_v{0}_FULL.zip' -f $pin.version)
$marker = $archive + '.extracted'
$root = Join-Path $extract 'Agora_Native_SDK_for_Windows_FULL\sdk'
if ((Test-Path -LiteralPath $marker -PathType Leaf) -and
    [IO.File]::ReadAllText($marker).Trim() -ieq $pin.sha256) {
    $layout = Get-SdkLayout $root
    if ($layout) { return $layout }
}

function Test-Archive([string]$path) {
    return (Test-Path -LiteralPath $path -PathType Leaf) -and
        ((Get-Item -LiteralPath $path).Length -eq $pin.size) -and
        ((Get-FileHash -LiteralPath $path -Algorithm SHA256).Hash -ieq $pin.sha256)
}

New-Item -ItemType Directory -Path $extract -Force | Out-Null
if (!(Test-Archive $archive)) {
    $download = $archive + '.download'
    try {
        Invoke-WebRequest -UseBasicParsing -Uri $pin.url -OutFile $download -TimeoutSec 600
        if (!(Test-Archive $download)) { throw 'Agora SDK download size or SHA-256 does not match the pin.' }
        Move-Item -LiteralPath $download -Destination $archive -Force
    } finally {
        if (Test-Path -LiteralPath $download) { Remove-Item -LiteralPath $download }
    }
}
if (Test-Path -LiteralPath $marker) { Remove-Item -LiteralPath $marker }
& tar.exe -xf $archive -C $extract
if ($LASTEXITCODE -ne 0) { throw 'Could not extract the Agora SDK.' }
$layout = Get-SdkLayout $root
if (!$layout) { throw 'The pinned Agora archive is missing required headers or x64 libraries.' }
[IO.File]::WriteAllText($marker, $pin.sha256 + [Environment]::NewLine)
return $layout
