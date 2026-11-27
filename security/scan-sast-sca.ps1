[CmdletBinding()]
param(
    [switch]$SkipComposeBuild
)

$ErrorActionPreference = 'Stop'

$Root = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$Artifacts = Join-Path $Root 'security\artifacts'
$ComposeFile = Join-Path $Root 'docker-compose.yml'

New-Item -ItemType Directory -Force -Path $Artifacts | Out-Null

function Invoke-DockerLogged(
    [string]$Name,
    [string[]]$Arguments,
    [int[]]$AllowedExitCodes = @(0, 1, 2)
) {
    $log = Join-Path $Artifacts ($Name + '.log')

    Write-Host "== $Name =="

    $previousPreference = $ErrorActionPreference

    try {
        $ErrorActionPreference = 'Continue'

        & docker @Arguments 2>&1 |
            Tee-Object -FilePath $log

        $code = $LASTEXITCODE
    }
    finally {
        $ErrorActionPreference = $previousPreference
    }

    "exit_code=$code" | Add-Content -Path $log

    if ($AllowedExitCodes -notcontains $code) {
        throw "$Name could not complete (exit code $code). See $log"
    }
}

& docker version | Out-Null

if ($LASTEXITCODE -ne 0) {
    throw 'Docker Desktop / Docker Engine is not available.'
}

if (-not $SkipComposeBuild) {
    Write-Host 'Pulling the declared runtime images and building both Go services.'

    & docker compose -f $ComposeFile pull db redis rabbitmq mailpit web

    if ($LASTEXITCODE -ne 0) {
        throw 'docker compose pull for runtime images failed.'
    }

    & docker compose -f $ComposeFile build --pull api worker

    if ($LASTEXITCODE -ne 0) {
        throw 'docker compose build for api/worker failed.'
    }
}

$commit = (& git -C $Root rev-parse HEAD).Trim()
$started = (Get-Date).ToString('o')

@(
    "baseline_or_current_commit=$commit"
    "started_at=$started"
    "host=$env:COMPUTERNAME"
) | Set-Content (Join-Path $Artifacts 'scan-metadata.txt')

if (Test-Path (Join-Path $Artifacts 'scanned-images.tsv')) {
    Remove-Item (Join-Path $Artifacts 'scanned-images.tsv') -Force
}

# Capture exact tool versions and image digests.
$versionLines = New-Object System.Collections.Generic.List[string]

$versionLines.Add("started_at=$started")

$versionCommands = @(
    @{
        Name = 'gosec'
        Image = 'ghcr.io/securego/gosec:latest'
        Args = @('-version')
    }
    @{
        Name = 'semgrep'
        Image = 'semgrep/semgrep:latest'
        Args = @('semgrep', '--version')
    }
    @{
        Name = 'gitleaks'
        Image = 'ghcr.io/gitleaks/gitleaks:latest'
        Args = @('version')
    }
    @{
        Name = 'trivy'
        Image = 'aquasec/trivy:latest'
        Args = @('--version')
    }
    @{
        Name = 'syft'
        Image = 'anchore/syft:latest'
        Args = @('version')
    }
)

foreach ($tool in $versionCommands) {
    $versionArgs = @(
        'run',
        '--rm',
        [string]$tool.Image
    ) + @($tool.Args)

    $previousPreference = $ErrorActionPreference

    try {
        $ErrorActionPreference = 'Continue'

        $version = & docker @versionArgs 2>&1
        $code = $LASTEXITCODE
    }
    finally {
        $ErrorActionPreference = $previousPreference
    }

    if ($code -ne 0) {
        throw "Could not obtain version for $($tool.Name). Docker exit code: $code"
    }

    $versionLines.Add("[$($tool.Name)] exit_code=$code")

    foreach ($line in $version) {
        $versionLines.Add([string]$line)
    }
}

$versionLines.Add('[runtime image digests]')

$runtimeImages = @(
    & docker compose -f $ComposeFile config --images |
        Where-Object { $_ -and $_.Trim() } |
        ForEach-Object { $_.Trim() } |
        Sort-Object -Unique
)

foreach ($runtimeImage in $runtimeImages) {
    $digest = & docker image inspect --format `
        '{{if .RepoDigests}}{{index .RepoDigests 0}}{{else}}local-image-no-repodigest{{end}}' `
        $runtimeImage 2>$null

    if (-not $digest) {
        $digest = '(no RepoDigest; locally built image)'
    }

    $versionLines.Add("$runtimeImage`t$digest")
}

$versionLines | Set-Content (Join-Path $Artifacts 'scanner-versions.txt')

$mount = "type=bind,source=$Root,target=/src"
$repoMount = "type=bind,source=$Root,target=/repo"

# SAST: Go source in both Go modules.
Invoke-DockerLogged 'gosec-api' @(
    'run', '--rm',
    '--mount', $mount,
    '-w', '/src/api',
    'ghcr.io/securego/gosec:latest',
    '-fmt', 'sarif',
    '-out', '/src/security/artifacts/gosec-api.sarif',
    './...'
) @(0, 1)

Invoke-DockerLogged 'gosec-worker' @(
    'run', '--rm',
    '--mount', $mount,
    '-w', '/src/worker',
    'ghcr.io/securego/gosec:latest',
    '-fmt', 'sarif',
    '-out', '/src/security/artifacts/gosec-worker.sarif',
    './...'
) @(0, 1)

# Cross-language SAST.
Invoke-DockerLogged 'semgrep-security-audit' @(
    'run', '--rm',
    '--mount', $mount,
    '-w', '/src',
    'semgrep/semgrep:latest',
    'semgrep', 'scan',
    '--config', 'p/security-audit',
    '--sarif',
    '--output', '/src/security/artifacts/semgrep-security-audit.sarif',
    '/src'
) @(0, 1, 2)

# Secrets: scan all Git refs/history.
Invoke-DockerLogged 'gitleaks-git-history' @(
    'run', '--rm',
    '--mount', $repoMount,
    '-w', '/repo',
    'ghcr.io/gitleaks/gitleaks:latest',
    'git',
    '--log-opts=--all',
    '--redact',
    '--report-format', 'json',
    '--report-path', '/repo/security/artifacts/gitleaks-history.json',
    '/repo'
) @(0, 1)

# Prepare a temporary clean copy of the working tree.
$workingScan = Join-Path $env:TEMP (
    'lr5-gitleaks-working-' + [guid]::NewGuid().ToString('N')
)

New-Item -ItemType Directory -Force -Path $workingScan | Out-Null

try {
    & robocopy `
        $Root `
        $workingScan `
        /E /NFL /NDL /NJH /NJS /NC /NS /NP `
        /XF '.env' '*.exe' `
        /XD (Join-Path $Root '.git') (Join-Path $Root '.idea') $Artifacts |
        Out-Null

    $copyCode = $LASTEXITCODE

    if ($copyCode -ge 8) {
        throw "Could not prepare Gitleaks working-tree copy (robocopy exit $copyCode)."
    }

    $workingMount = "type=bind,source=$workingScan,target=/scan,readonly"
    $reportsMount = "type=bind,source=$Artifacts,target=/reports"

    Invoke-DockerLogged 'gitleaks-working-tree' @(
        'run', '--rm',
        '--mount', $workingMount,
        '--mount', $reportsMount,
        'ghcr.io/gitleaks/gitleaks:latest',
        'dir', '/scan',
        '--redact',
        '--report-format', 'json',
        '--report-path', '/reports/gitleaks-working-tree.json'
    ) @(0, 1)
}
finally {
    Remove-Item -LiteralPath $workingScan -Recurse -Force -ErrorAction SilentlyContinue
}

# SCA: application dependencies and configuration.
Invoke-DockerLogged 'trivy-filesystem' @(
    'run', '--rm',
    '--mount', $mount,
    '-w', '/src',
    'aquasec/trivy:latest',
    'fs',
    '--scanners', 'vuln,misconfig,secret',
    '--exit-code', '1',
    '--format', 'json',
    '--output', '/src/security/artifacts/trivy-filesystem.json',
    '--skip-dirs', '.git',
    '--skip-dirs', '.idea',
    '--skip-dirs', 'security/artifacts',
    '--skip-files', '.env',
    '/src'
) @(0, 1)

# CycloneDX SBOM for the source tree.
Invoke-DockerLogged 'syft-source-sbom' @(
    'run', '--rm',
    '--mount', $mount,
    '-w', '/src',
    'anchore/syft:latest',
    'dir:/src',
    '-o', 'cyclonedx-json=/src/security/artifacts/sbom-source.cdx.json'
) @(0)

# Scan every image declared by docker compose.
$images = @(
    & docker compose -f $ComposeFile config --images |
        Where-Object { $_ -and $_.Trim() } |
        ForEach-Object { $_.Trim() } |
        Sort-Object -Unique
)

if ($images.Count -eq 0) {
    throw 'docker compose config --images returned no images.'
}

$index = 0

foreach ($image in $images) {
    $index++

    $safeName = ($image -replace '[^a-zA-Z0-9._-]', '_')

    $archive = "security/artifacts/image-$index-$safeName.tar"
    $archiveHost = Join-Path $Root ($archive -replace '/', '\')
    $archiveInContainer = '/src/' + $archive.Replace('\', '/')

    Write-Host "== image $image =="

    & docker image inspect $image *> $null

    if ($LASTEXITCODE -ne 0) {
        throw "Image $image is not present locally. Run docker compose build/pull first."
    }

    & docker save --output $archiveHost $image

    if ($LASTEXITCODE -ne 0) {
        throw "Could not export image $image."
    }

    Invoke-DockerLogged "trivy-image-$index" @(
        'run', '--rm',
        '--mount', $mount,
        'aquasec/trivy:latest',
        'image',
        '--input', $archiveInContainer,
        '--exit-code', '1',
        '--format', 'json',
        '--output', "/src/security/artifacts/trivy-image-$index.json"
    ) @(0, 1)

    Invoke-DockerLogged "trivy-image-sbom-$index" @(
        'run', '--rm',
        '--mount', $mount,
        'aquasec/trivy:latest',
        'image',
        '--input', $archiveInContainer,
        '--format', 'cyclonedx',
        '--output', "/src/security/artifacts/sbom-image-$index.cdx.json"
    ) @(0, 1)

    Invoke-DockerLogged "syft-image-sbom-$index" @(
        'run', '--rm',
        '--mount', $mount,
        'anchore/syft:latest',
        "docker-archive:/src/$archive",
        '-o',
        "cyclonedx-json=/src/security/artifacts/sbom-image-$index-syft.cdx.json"
    ) @(0)

    Remove-Item -LiteralPath $archiveHost -Force

    "$index`t$image" | Add-Content (Join-Path $Artifacts 'scanned-images.tsv')
}

Write-Host ''
Write-Host "SAST/SCA scans finished. Raw output is in: $Artifacts"
Write-Host 'Non-zero scanner exit codes can indicate findings; review the associated logs and JSON/SARIF files.'
Write-Host 'Do not publish scan artifacts containing secret metadata without reviewing/redacting them first.'