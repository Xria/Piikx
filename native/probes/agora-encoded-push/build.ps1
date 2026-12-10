#requires -Version 7.0
# Builds the ADR-P0005 encoded-push probe into the ignored build/agora-native-spike
# work directory. The private note research/agora-native-encoded-push.zh-CN.md
# owns the procedure and results.
param(
    [string] $Sdk = (Join-Path $PSScriptRoot '../../../build/agora-native-sdk/x/Agora_Native_SDK_for_Windows_FULL/sdk'),
    [string] $WorkDir = (Join-Path $PSScriptRoot '../../../build/agora-native-spike')
)
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true

$sdk = (Resolve-Path -LiteralPath $Sdk).Path
$includes = Join-Path $sdk 'high_level_api/include'
$vendorBin = Join-Path $sdk 'x86_64'
$bin = Join-Path $WorkDir 'bin'
$scratch = Join-Path $WorkDir 'build-tmp'
New-Item -ItemType Directory -Force -Path $bin, $scratch | Out-Null

$vswhere = Join-Path ${env:ProgramFiles(x86)} 'Microsoft Visual Studio/Installer/vswhere.exe'
$vs = & $vswhere -latest -products '*' -requires Microsoft.VisualStudio.Component.VC.Tools.x86.x64 -property installationPath
if (-not $vs) { throw 'Visual Studio x64 C++ tools were not found.' }

$previousTemp = $env:TEMP
$previousTmp = $env:TMP
$previousPath = $env:Path
Push-Location -LiteralPath $PSScriptRoot
try {
    $env:TEMP = $scratch
    $env:TMP = $scratch
    $env:Path = "$(Split-Path -Parent $vswhere);$env:Path"
    Import-Module (Join-Path $vs 'Common7/Tools/Microsoft.VisualStudio.DevShell.dll')
    Enter-VsDevShell -VsInstallPath $vs -SkipAutomaticLocation -DevCmdArguments '-arch=x64 -host_arch=x64'

    $exe = Join-Path $bin 'agora_encoded_push.exe'
    $obj = Join-Path $scratch 'publisher.obj'
    $source = Join-Path $PSScriptRoot 'publisher.cpp'
    $importLib = Join-Path $vendorBin 'agora_rtc_sdk.dll.lib'
    & cl.exe /nologo /std:c++17 /EHsc /O2 /MT /W4 /utf-8 /external:W0 "/external:I$includes" "/Fo$obj" "/Fe$exe" $source $importLib delayimp.lib crypt32.lib windowsapp.lib /link /MACHINE:X64 /DELAYLOAD:agora_rtc_sdk.dll

    # Walk the static and delay-load import tables. Optional Agora extensions
    # are disabled in the publisher's RtcEngineContext.
    $pending = [System.Collections.Generic.Queue[string]]::new()
    $copied = [System.Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
    $pending.Enqueue($exe)
    while ($pending.Count) {
        $image = $pending.Dequeue()
        $imports = & dumpbin.exe /nologo /dependents $image
        $imports | Out-Host
        foreach ($line in $imports) {
            if ($line -match '^\s+([\w.-]+\.dll)\s*$') {
                $name = $Matches[1]
                $sourceDll = Join-Path $vendorBin $name
                if ((Test-Path -LiteralPath $sourceDll -PathType Leaf) -and $copied.Add($name)) {
                    Copy-Item -LiteralPath $sourceDll -Destination $bin -Force
                    $pending.Enqueue($sourceDll)
                }
            }
        }
    }
    if (-not $copied.Contains('agora_rtc_sdk.dll')) { throw 'Agora import missing from the executable.' }
    $copied | Sort-Object | ForEach-Object { Get-Item -LiteralPath (Join-Path $bin $_) } |
        Select-Object Name, Length | Format-Table -AutoSize
} finally {
    Pop-Location
    $env:TEMP = $previousTemp
    $env:TMP = $previousTmp
    $env:Path = $previousPath
}
