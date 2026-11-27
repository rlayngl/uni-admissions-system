[CmdletBinding()]
param()

$ErrorActionPreference = 'Stop'

$ProjectRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$EnvPath = Join-Path $ProjectRoot '.env'
$ExamplePath = Join-Path $ProjectRoot '.env.example'

function New-RandomBytes([int]$Count) {
    $bytes = New-Object byte[] $Count
    $rng = [System.Security.Cryptography.RandomNumberGenerator]::Create()

    try {
        $rng.GetBytes($bytes)
    }
    finally {
        $rng.Dispose()
    }

    return ,$bytes
}

function New-HexSecret([int]$Count = 32) {
    return ([BitConverter]::ToString((New-RandomBytes $Count))).Replace('-', '').ToLowerInvariant()
}

function New-Base64Key {
    return [Convert]::ToBase64String((New-RandomBytes 32))
}

function Set-EnvValue(
    [string]$Text,
    [string]$Name,
    [string]$Value
) {
    $lines = [System.Collections.Generic.List[string]]::new()

    foreach ($existingLine in [regex]::Split($Text, "\r?\n")) {
        if ($existingLine -ne '') {
            $lines.Add($existingLine)
        }
    }

    $pattern = '^\s*' + [regex]::Escape($Name) + '\s*='
    $found = $false

    for ($index = 0; $index -lt $lines.Count; $index++) {
        if ($lines[$index] -match $pattern) {
            $lines[$index] = $Name + '=' + $Value
            $found = $true
        }
    }

    if (-not $found) {
        $lines.Add($Name + '=' + $Value)
    }

    return ($lines -join "`r`n") + "`r`n"
}

function Get-EnvValue(
    [string]$Text,
    [string]$Name
) {
    $pattern = '(?m)^' + [regex]::Escape($Name) + '=(.*)$'
    $match = [regex]::Match($Text, $pattern)

    if (-not $match.Success) {
        return $null
    }

    return $match.Groups[1].Value.Trim()
}

$hasEnvironmentAssignments = $false

if (Test-Path $EnvPath) {
    $content = [IO.File]::ReadAllText($EnvPath)

    $hasEnvironmentAssignments = [regex]::IsMatch(
        $content,
        '(?m)^\s*[A-Za-z_][A-Za-z0-9_]*\s*='
    )
}

if ($hasEnvironmentAssignments) {
    foreach ($name in @(
        'USER_ID_ENCRYPTION_KEY',
        'USER_ID_LOOKUP_KEY'
    )) {
        $value = Get-EnvValue $content $name

        if (
            $null -eq $value -or
            $value -eq '' -or
            $value -eq 'GENERATE_WITH_SECURITY_INIT_SCRIPT'
        ) {
            throw "$name is missing in an existing .env. Restore the original key from your secure backup. This script will not replace it."
        }

        try {
            $decoded = [Convert]::FromBase64String($value)
        }
        catch {
            throw "$name is not valid Base64. It was not changed."
        }

        if ($decoded.Length -ne 32) {
            throw "$name must decode to exactly 32 bytes. It was not changed."
        }
    }

    $encBytes = [Convert]::FromBase64String(
        (Get-EnvValue $content 'USER_ID_ENCRYPTION_KEY')
    )

    $lookupBytes = [Convert]::FromBase64String(
        (Get-EnvValue $content 'USER_ID_LOOKUP_KEY')
    )

    if (
        [Convert]::ToBase64String($encBytes) -eq
        [Convert]::ToBase64String($lookupBytes)
    ) {
        throw 'Encryption and lookup keys must be different. Existing keys were not changed.'
    }

    Write-Host 'Existing .env validated. No values were modified or printed.'
    exit 0
}

if (-not (Test-Path $ExamplePath)) {
    throw '.env.example was not found.'
}

$content = [IO.File]::ReadAllText($ExamplePath)

$pgPassword = New-HexSecret
$appPassword = New-HexSecret
$workerPassword = New-HexSecret
$redisPassword = New-HexSecret
$rabbitPassword = New-HexSecret
$pepper = New-HexSecret

$encryptionKey = New-Base64Key
$lookupKey = New-Base64Key

$content = Set-EnvValue $content 'POSTGRES_PASSWORD' $pgPassword
$content = Set-EnvValue $content 'APP_DB_PASSWORD' $appPassword

$content = Set-EnvValue `
    $content `
    'DATABASE_URL' `
    "postgres://documents_app:${appPassword}@db:5432/documents?sslmode=disable"

$content = Set-EnvValue $content 'WORKER_DB_PASSWORD' $workerPassword

$content = Set-EnvValue `
    $content `
    'WORKER_DATABASE_URL' `
    "postgres://documents_worker:${workerPassword}@db:5432/documents?sslmode=disable"

$content = Set-EnvValue $content 'PASSWORD_PEPPER' $pepper
$content = Set-EnvValue $content 'REDIS_PASSWORD' $redisPassword
$content = Set-EnvValue $content 'RABBITMQ_PASSWORD' $rabbitPassword

$content = Set-EnvValue `
    $content `
    'AMQP_URL' `
    "amqp://documents_worker:${rabbitPassword}@rabbitmq:5672/"

$content = Set-EnvValue $content 'USER_ID_ENCRYPTION_KEY' $encryptionKey
$content = Set-EnvValue $content 'USER_ID_LOOKUP_KEY' $lookupKey

[IO.File]::WriteAllText(
    $EnvPath,
    $content,
    ([System.Text.UTF8Encoding]::new($false))
)

Write-Host 'Created .env with unique local secrets and independent 256-bit owner-ID keys. Secret values were not printed.'