[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [string]$Token,

    [switch]$IncludeActive
)

$ErrorActionPreference = 'Stop'

$Root = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$Artifacts = Join-Path $Root 'security\artifacts'

New-Item -ItemType Directory -Force -Path $Artifacts | Out-Null

& docker inspect api *> $null

if ($LASTEXITCODE -ne 0) {
    throw 'Container api is not running. Start the local Compose stack first.'
}

$networkJson = & docker inspect api --format '{{json .NetworkSettings.Networks}}'
$networkObject = $networkJson | ConvertFrom-Json
$network = $networkObject.PSObject.Properties.Name | Select-Object -First 1

if (-not $network) {
    throw 'Could not detect the Compose network for api.'
}

if ($IncludeActive) {
    Write-Warning 'Active DAST sends attack payloads and may create or modify records. Use a disposable local database.'

    $confirmation = Read-Host 'Type YES to confirm that this is your own local test instance with disposable data'

    if ($confirmation -cne 'YES') {
        throw 'Active scan cancelled.'
    }
}

$mount = "type=bind,source=$Root,target=/zap/wrk"
$image = 'ghcr.io/zaproxy/zaproxy:stable'

$previousPreference = $ErrorActionPreference

try {
    $ErrorActionPreference = 'Continue'

    & docker pull $image
    $pullCode = $LASTEXITCODE

    if ($pullCode -ne 0) {
        throw "Could not pull ZAP image. Docker exit code: $pullCode"
    }

    $zapVersion = & docker run --rm $image zap.sh -version 2>&1
    $versionCode = $LASTEXITCODE
}
finally {
    $ErrorActionPreference = $previousPreference
}

if ($versionCode -ne 0) {
    throw "Could not query the ZAP image version. Docker exit code: $versionCode"
}

$zapVersion | Set-Content (Join-Path $Artifacts 'zap-version.txt')

$zapVersion | Set-Content (Join-Path $Artifacts 'zap-version.txt')

$previousAuthHeaderValue = $env:ZAP_AUTH_HEADER_VALUE

function Invoke-Zap(
    [string]$Name,
    [bool]$Authenticated,
    [bool]$Active
) {
    $mode = if ($Active) {
        'active'
    }
    else {
        'passive'
    }

    $authSuffix = if ($Authenticated) {
        'authenticated'
    }
    else {
        'unauthenticated'
    }

    $html = "/zap/wrk/security/artifacts/zap-$authSuffix-$mode.html"
    $json = "/zap/wrk/security/artifacts/zap-$authSuffix-$mode.json"
    $markdown = "/zap/wrk/security/artifacts/zap-$authSuffix-$mode.md"

    $dockerArgs = @(
        'run',
        '--rm',
        '--network', $network,
        '--mount', $mount
    )

    if ($Authenticated) {
        $env:ZAP_AUTH_HEADER_VALUE = "Bearer $Token"

        $dockerArgs += @(
            '-e', 'ZAP_AUTH_HEADER=Authorization',
            '-e', 'ZAP_AUTH_HEADER_VALUE',
            '-e', 'ZAP_AUTH_HEADER_SITE=api'
        )
    }

    $dockerArgs += @(
        $image,
        'zap-api-scan.py',
        '-t', '/zap/wrk/security/openapi.yaml',
        '-f', 'openapi',
        '-r', $html,
        '-J', $json,
        '-w', $markdown,
        '-I'
    )

    if (-not $Active) {
        $dockerArgs += '-S'
    }

    Write-Host "== $Name =="

    $code = -1
    $previousPreference = $ErrorActionPreference

    try {
        # ZAP and Docker write normal informational messages to stderr.
        # Do not let PowerShell terminate the pipeline because of them.
        $ErrorActionPreference = 'Continue'

        & docker @dockerArgs 2>&1 |
            Tee-Object -FilePath (Join-Path $Artifacts ("$Name.log"))

        $code = $LASTEXITCODE
    }
    finally {
        $ErrorActionPreference = $previousPreference
    }

    "exit_code=$code" |
        Add-Content (Join-Path $Artifacts ("$Name.log"))

    if ($code -eq 3) {
        throw "ZAP failed to execute $Name. Inspect its log."
    }

    if ($code -in @(1, 2)) {
        Write-Warning "ZAP reported alerts in $Name; inspect the JSON and HTML report."
    }
}

try {
    Invoke-Zap 'zap-unauthenticated-passive' $false $false

    if ($IncludeActive) {
        Invoke-Zap 'zap-unauthenticated-active' $false $true
    }

    Invoke-Zap 'zap-authenticated-passive' $true $false

    if ($IncludeActive) {
        Invoke-Zap 'zap-authenticated-active' $true $true
    }
}
finally {
    $env:ZAP_AUTH_HEADER_VALUE = $previousAuthHeaderValue
}

Write-Host "ZAP reports saved under $Artifacts"

Write-Warning 'Review reports for Authorization headers before sharing them. Do not send access tokens in screenshots or logs.'