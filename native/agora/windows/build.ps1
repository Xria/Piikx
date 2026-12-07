[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [string]$OutputDirectory,
    [string]$Sdk,
    [switch]$Check
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$repositoryRoot = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '..\..\..'))
$outputPath = [IO.Path]::GetFullPath($OutputDirectory).TrimEnd('\')
$repositoryPrefix = $repositoryRoot + '\'
$buildPrefix = Join-Path $repositoryRoot 'build\'
if ($outputPath.Equals($repositoryRoot, [StringComparison]::OrdinalIgnoreCase) -or
    ($outputPath.StartsWith($repositoryPrefix, [StringComparison]::OrdinalIgnoreCase) -and
     !$outputPath.StartsWith($buildPrefix, [StringComparison]::OrdinalIgnoreCase))) {
    throw 'OutputDirectory must be below build/ or outside the repository.'
}

$vswhere = Join-Path ([Environment]::GetEnvironmentVariable('ProgramFiles(x86)')) 'Microsoft Visual Studio\Installer\vswhere.exe'
$installationPath = & $vswhere -latest -products '*' -requires Microsoft.VisualStudio.Component.VC.Tools.x86.x64 -property installationPath
if (!$installationPath) { throw 'Visual Studio x64 C++ Build Tools were not found.' }
$developerCommand = Join-Path $installationPath 'Common7\Tools\VsDevCmd.bat'

function Invoke-Toolchain([string]$command) {
    & cmd.exe /d /s /c ('call "{0}" -arch=x64 -host_arch=x64 >nul && {1}' -f $developerCommand,$command)
    if ($LASTEXITCODE -ne 0) { throw "Agora helper toolchain command failed with exit code $LASTEXITCODE." }
}

$dependency = & (Join-Path $PSScriptRoot 'get-agora-sdk.ps1') -Sdk $Sdk
New-Item -ItemType Directory -Path $outputPath -Force | Out-Null
$exe = Join-Path $outputPath 'piik-agora-publish.exe'
$flags = '/nologo /std:c++20 /EHsc /O2 /W4 /WX /MT /utf-8 /DUNICODE /D_UNICODE /DWIN32_LEAN_AND_MEAN /DNOMINMAX /D_ITERATOR_DEBUG_LEVEL=0'
Invoke-Toolchain ('cl.exe {0} /external:W0 /external:I"{1}" "{2}" /Fo:"{3}" /Fe:"{4}" "{5}" delayimp.lib crypt32.lib /link /MACHINE:X64 /DELAYLOAD:agora_rtc_sdk.dll' -f
    $flags,$dependency.Include,(Join-Path $PSScriptRoot 'main.cpp'),(Join-Path $outputPath 'main.obj'),$exe,$dependency.ImportLib) | Out-Host

# The toolchain is the same for each image. Resolve dumpbin once for the walk.
$tool = @(Invoke-Toolchain 'where.exe dumpbin.exe')[0]
$pending = [Collections.Generic.Queue[string]]::new()
$found = [Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
$pending.Enqueue($exe)
while ($pending.Count) {
    $imports = & $tool /nologo /dependents ($pending.Dequeue())
    if ($LASTEXITCODE -ne 0) { throw 'Could not inspect Agora helper dependencies.' }
    foreach ($line in $imports) {
        if ($line -notmatch '^\s+([\w.-]+\.dll)\s*$') { continue }
        $name = $Matches[1]
        $vendorDll = Join-Path $dependency.VendorBin $name
        if (Test-Path -LiteralPath $vendorDll -PathType Leaf) {
            if ($dependency.RequiredDlls -notcontains $name) { throw "Unexpected Agora runtime dependency: $name" }
            if ($found.Add($name)) { $pending.Enqueue($vendorDll) }
        } elseif ($name -notlike 'api-ms-win-*' -and $name -notlike 'ext-ms-win-*' -and
                  !(Test-Path -LiteralPath (Join-Path ([Environment]::SystemDirectory) $name) -PathType Leaf)) {
            throw "Unresolved Agora helper dependency: $name"
        }
    }
}
if (!$found.SetEquals([string[]]$dependency.RequiredDlls)) { throw 'Agora runtime dependencies differ from the pinned list.' }
foreach ($name in $dependency.RequiredDlls) {
    Copy-Item -LiteralPath (Join-Path $dependency.VendorBin $name) -Destination $outputPath -Force
}

if ($Check) {
    $test = Join-Path $outputPath 'publisher_core.test.exe'
    Invoke-Toolchain ('cl.exe {0} "{1}" /Fo:"{2}" /Fe:"{3}" /link /MACHINE:X64' -f
        $flags,(Join-Path $PSScriptRoot 'publisher_core.test.cpp'),(Join-Path $outputPath 'publisher_core.test.obj'),$test) | Out-Host
    & $test
    if ($LASTEXITCODE -ne 0) { throw 'Agora publisher core tests failed.' }
    $probe = & $exe --probe
    if ($LASTEXITCODE -ne 0 -or ($probe -join [Environment]::NewLine) -cne '{"protocol":1,"helper":"piik-agora-publish"}') {
        throw 'Agora publisher protocol probe failed.'
    }
    Write-Host $probe
}
Write-Output $exe
