[CmdletBinding()]
param()

$ErrorActionPreference = 'Stop'

$ProjectRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$EnvPath = Join-Path $ProjectRoot '.env'

if (-not (Test-Path $EnvPath)) {
    throw 'The .env file is missing. Run .\security\init-env.ps1 first.'
}

$DockerArgs = @(
    'run',
    '--rm',
    '--mount', "type=bind,source=$ProjectRoot,target=/workspace",
    '--workdir', '/workspace/api',
    'golang:1.27.4-alpine3.24',
    'go', 'run', './cmd/channel-keygen',
    '-env', '/workspace/.env',
    '-public', '/workspace/web/channel-key.js'
)

& docker @DockerArgs
if ($LASTEXITCODE -ne 0) {
    throw 'Channel key generation failed. Existing keys were not intentionally rotated.'
}
