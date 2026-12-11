#Requires -Version 7.4
[CmdletBinding(SupportsShouldProcess)]
param(
    [string]$Repository = (Split-Path -Parent $PSScriptRoot),
    [string]$OutputRoot = (Join-Path $PSScriptRoot '..\..\PIIK-project\releases'),
    [ValidateRange(0, [int]::MaxValue)]
    [int]$KeepDevelopment = 3
)

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true

$Repository = (Resolve-Path -LiteralPath $Repository).ProviderPath
$OutputRoot = [IO.Path]::TrimEndingDirectorySeparator((Resolve-Path -LiteralPath $OutputRoot).ProviderPath)
$tags = [Collections.Generic.HashSet[string]]::new([StringComparer]::Ordinal)
foreach ($tag in (git -C $Repository tag --list)) {
    [void]$tags.Add($tag)
}

# The stamp follows the 12-character revision and its separator.
$builds = Get-ChildItem -LiteralPath $OutputRoot -Directory -Force -Attributes !ReparsePoint |
    Where-Object Name -cmatch '^[0-9a-f]{12}-\d{8}-\d{9}$' |
    Sort-Object { $_.Name.Substring(13) }, Name -Descending

$keptDevelopment = 0
foreach ($build in $builds) {
    $version = $null
    try {
        $release = Get-ChildItem -LiteralPath $build.FullName -File -Force -Filter 'piik-*.release.json' |
            Where-Object Name -cmatch '^piik-[0-9a-f]{7}\.release\.json$' |
            Select-Object -First 1
        if ($release) {
            $manifest = Get-Content -LiteralPath $release.FullName -Raw | ConvertFrom-Json -AsHashtable
            $version = $manifest.version
        }
    }
    catch {
        # Missing or unreadable release metadata leaves the build under development retention.
    }

    if ($version -is [string] -and $tags.Contains($version)) {
        Write-Output "Kept released: $($build.Name) ($version)"
        continue
    }

    $appChecksum = Join-Path $build.FullName 'windows-app\piik-app-windows-amd64.zip.sha256'
    $serverChecksum = Get-ChildItem -LiteralPath $build.FullName -File -Force -Filter 'piik-custom-*-amd64.tar.sha256' |
        Select-Object -First 1
    if ($keptDevelopment -lt $KeepDevelopment -and $serverChecksum -and (Test-Path -LiteralPath $appChecksum -PathType Leaf)) {
        $keptDevelopment++
        Write-Output "Kept development: $($build.Name)"
        continue
    }

    try {
        if ($build.Parent.FullName -ne $OutputRoot) {
            throw 'The build directory is outside the release output root.'
        }
        if ($PSCmdlet.ShouldProcess($build.FullName, 'Remove private build')) {
            Remove-Item -LiteralPath $build.FullName -Recurse -Force -Confirm:$false
            Write-Output "Removed: $($build.Name)"
        }
    }
    catch {
        Write-Warning "Could not remove private build $($build.Name): $_"
    }
}
