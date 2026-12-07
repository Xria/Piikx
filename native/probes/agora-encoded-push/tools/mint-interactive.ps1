#requires -Version 7.1
# Prompts for the Agora App ID and App Certificate in this window only, mints
# one-hour probe tokens plus random encryption parameters into the ignored
# build/agora-native-spike/tokens-live.json, and clears both from the session.
# Delete tokens-live.json after the run; mint.mjs refuses to overwrite it.
$ErrorActionPreference = 'Stop'
$mint = Join-Path $PSScriptRoot 'mint.mjs'
$workDir = Join-Path $PSScriptRoot '../../../../build/agora-native-spike'
New-Item -ItemType Directory -Force -Path $workDir | Out-Null
Set-Location -LiteralPath $workDir
$out = Join-Path (Get-Location) 'tokens-live.json'
$channel = 'piik-spike-' + [Guid]::NewGuid().ToString('N').Substring(0, 10)
Write-Host 'Piik Agora native probe: mint test tokens (input is masked and never saved).'
$env:AGORA_APP_ID = Read-Host 'Agora App ID' -MaskInput
$env:AGORA_APP_CERTIFICATE = Read-Host 'Agora App Certificate' -MaskInput
try {
    node $mint --channel $channel --publisher-uid 4242 --viewer-uid 4343 --lifetime-sec 3600 --out $out
    if ($LASTEXITCODE -ne 0) { throw 'mint failed' }
    Write-Host "Done. Tokens for channel $channel are valid for 1 hour. You can close this window."
} finally {
    Remove-Item Env:AGORA_APP_ID, Env:AGORA_APP_CERTIFICATE -ErrorAction SilentlyContinue
}
