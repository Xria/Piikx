#Requires -Version 7.4
[CmdletBinding()]
param(
    [string]$Repository = (Split-Path -Parent $PSScriptRoot),
    [string]$OutputRoot = (Join-Path $PSScriptRoot '..\..\PIIK-project\releases'),
    # Approved in a new App configuration, so friends can use the private Site at once.
    [string]$AppDefaultSite = 'https://198.51.100.42/piik/'
)

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true

$Repository = (Resolve-Path -LiteralPath $Repository).Path
$OutputRoot = [IO.Path]::GetFullPath($OutputRoot)
$relativeOutput = [IO.Path]::GetRelativePath($Repository, $OutputRoot)
if ($relativeOutput -ne '..' -and
    -not $relativeOutput.StartsWith("..$([IO.Path]::DirectorySeparatorChar)") -and
    -not [IO.Path]::IsPathRooted($relativeOutput)) {
    throw 'The release output root must be outside the source worktree.'
}

Push-Location -LiteralPath $Repository
try {
    # The private branch is named after the newest upstream release it has merged.
    $upstreamTag = (git describe --tags --abbrev=0 --match 'v[0-9]*' HEAD).Trim()
    $privateBranch = "my-piik-$upstreamTag"
    if ((git branch --show-current).Trim() -ne $privateBranch) {
        throw "Private packaging requires the $privateBranch branch, named after merged upstream $upstreamTag."
    }
    if (git status --porcelain) {
        throw 'Commit your changes and clear untracked files before packaging.'
    }

    $requiredGo = [regex]::Match((Get-Content -LiteralPath 'go.mod' -Raw), '(?m)^go ([0-9.]+)\r?$').Groups[1].Value
    $go = if ($env:PIIK_GO) { $env:PIIK_GO } else { 'go' }
    $installedGo = (& $go env GOVERSION).Trim()
    if ($installedGo -ne "go$requiredGo") {
        throw "This checkout requires Go $requiredGo. The current toolchain reports $installedGo."
    }

    if (-not (Get-Command docker -ErrorAction SilentlyContinue)) {
        throw 'Docker CLI was not found. Start a Linux Docker engine before packaging.'
    }
    if ((docker info --format '{{.OSType}}').Trim() -ne 'linux') {
        throw 'The active Docker engine must be in Linux container mode.'
    }

    $revision = (git rev-parse HEAD).Trim()
    $previousRelease = [string](git for-each-ref --format='%(objectname)' refs/heads/release)
    if (-not $previousRelease) { $previousRelease = '0' * 40 }
    $buildId = $revision.Substring(0, 12)
    $image = "piik-local:custom-$buildId"
    $stamp = (Get-Date).ToUniversalTime().ToString('yyyyMMdd-HHmmssfff')
    $release = Join-Path $OutputRoot "$buildId-$stamp"
    $appOutput = Join-Path $release 'windows-app'
    New-Item -ItemType Directory -Force -Path $OutputRoot | Out-Null

    npm.cmd ci
    npm.cmd run typecheck
    node scripts/package-server-release.mjs $release --os linux --arch amd64 --container-image $image
    npm.cmd run check:container -- $image $revision

    $archiveName = "piik-custom-$buildId-amd64.tar"
    $archive = Join-Path $release $archiveName
    docker image save --output $archive $image
    $hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $archive).Hash.ToLowerInvariant()
    [IO.File]::WriteAllText("$archive.sha256", "$hash  $archiveName`n", [Text.Encoding]::ASCII)

    # Windows cannot archive the Linux Server, so the App's provenance input is
    # this revision's Windows Server release.
    $serverProvenance = Join-Path $release 'server-windows'
    node scripts/package-server-release.mjs $serverProvenance --os windows --arch amd64
    $agoraOutput = Join-Path $Repository 'build\agora-publish'
    & (Join-Path $Repository 'native\agora\windows\build.ps1') -OutputDirectory $agoraOutput -Check
    $env:PIIK_APP_DEFAULT_SITE = $AppDefaultSite
    node scripts/package-app-candidate.mjs $serverProvenance windows-amd64 $appOutput --agora $agoraOutput

    $appDirectory = Join-Path $appOutput 'piik-app-windows-amd64'
    Expand-Archive -LiteralPath (Join-Path $appOutput 'piik-app-windows-amd64.zip') -DestinationPath $appDirectory
    $appExecutable = (Get-Item -LiteralPath (Join-Path $appDirectory 'piik-app.exe')).FullName

    $workspace = Split-Path -Parent $OutputRoot
    $ignorePath = Join-Path $workspace '.gitignore'
    $ignoreText = if (Test-Path -LiteralPath $ignorePath) { [IO.File]::ReadAllText($ignorePath) } else { '' }
    if (($ignoreText -split '\r?\n') -notcontains '/Piik App.lnk') {
        $prefix = if ($ignoreText.Length -gt 0 -and -not $ignoreText.EndsWith([char]10)) { [Environment]::NewLine } else { '' }
        [IO.File]::AppendAllText($ignorePath, "$prefix/Piik App.lnk$([Environment]::NewLine)")
    }

    $shortcutPath = Join-Path $workspace 'Piik App.lnk'
    $shell = New-Object -ComObject WScript.Shell
    $shortcut = $shell.CreateShortcut($shortcutPath)
    $shortcut.TargetPath = $appExecutable
    $shortcut.WorkingDirectory = $appDirectory
    $shortcut.IconLocation = "$appExecutable,0"
    $shortcut.Description = "Piik App $buildId"
    $shortcut.Save()

    git update-ref -m "Package verified Server and Windows App $buildId" refs/heads/release $revision $previousRelease

    Write-Output "Image: $image"
    Write-Output "Archive: $archive"
    Write-Output "Checksum: $archive.sha256"
    Write-Output "Windows App: $(Join-Path $appOutput 'piik-app-windows-amd64.zip')"
    Write-Output "App checksum: $(Join-Path $appOutput 'piik-app-windows-amd64.zip.sha256')"
    Write-Output "App directory: $appDirectory"
    Write-Output "App shortcut: $shortcutPath"
    Write-Output "Release revision: $revision"
}
finally {
    Pop-Location
}
