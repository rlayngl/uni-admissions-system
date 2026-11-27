[CmdletBinding()]
param(
    [string]$BaseUrl = 'http://localhost:8080/api/v1',
    [string]$Student1Password = 'Student-Demo-2026!',
    [string]$Student2Password = 'Student-Demo-2026!',
    [string]$AdminPassword = 'Staff-Demo-2026!',
    [string]$TechPassword = 'Tech-Demo-2026!'
)

$ErrorActionPreference = 'Stop'

$ProjectRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$ComposeFile = Join-Path $ProjectRoot 'docker-compose.yml'

function Invoke-Api {
    param(
        [string]$Method,
        [string]$Path,
        [string]$Token = '',
        [object]$Body = $null,
        [string]$IdempotencyKey = ''
    )

    $headers = @{
        Accept = 'application/json'
    }

    if ($Token) {
        $headers.Authorization = "Bearer $Token"
    }

    if ($IdempotencyKey) {
        $headers['Idempotency-Key'] = $IdempotencyKey
    }

    $params = @{
        Uri = ($BaseUrl.TrimEnd('/') + $Path)
        Method = $Method
        Headers = $headers
        UseBasicParsing = $true
        TimeoutSec = 20
    }

    if ($null -ne $Body) {
        $params.ContentType = 'application/json'
        $params.Body = ($Body | ConvertTo-Json -Depth 10 -Compress)
    }

    try {
        $response = Invoke-WebRequest @params

        return [pscustomobject]@{
            Status = [int]$response.StatusCode
            Body = [string]$response.Content
        }
    }
    catch {
        $response = $_.Exception.Response

        if ($null -eq $response) {
            throw
        }

        $status = [int]$response.StatusCode
        $bodyText = ''

        try {
            $stream = $response.GetResponseStream()

            if ($stream) {
                $reader = New-Object System.IO.StreamReader($stream)

                try {
                    $bodyText = $reader.ReadToEnd()
                }
                finally {
                    $reader.Dispose()
                }
            }
        }
        catch {
        }

        return [pscustomobject]@{
            Status = $status
            Body = $bodyText
        }
    }
}

function Assert-Status(
    [string]$Name,
    $Response,
    [int]$Expected
) {
    if ($Response.Status -ne $Expected) {
        throw "$Name failed: expected HTTP $Expected, received HTTP $($Response.Status). Body: $($Response.Body)"
    }

    Write-Host "PASS  $Name -> HTTP $Expected"
}

function Read-Json($Response) {
    if (-not $Response.Body) {
        return $null
    }

    return ($Response.Body | ConvertFrom-Json)
}

function Invoke-RedisDel([string[]]$Keys) {
    $dockerArgs = @(
        'compose',
        '-f', $ComposeFile,
        'exec', '-T',
        'redis',
        'sh', '-c',
        'REDISCLI_AUTH="$REDIS_PASSWORD" redis-cli DEL "$@" >/dev/null',
        'sh'
    ) + $Keys

    & docker @dockerArgs

    if ($LASTEXITCODE -ne 0) {
        throw 'Could not clear the local rate-limit test counters in Redis.'
    }
}

function Invoke-RedisClearPattern([string]$Pattern) {
    $script = 'REDISCLI_AUTH="$REDIS_PASSWORD" redis-cli --scan --pattern "$1" | while IFS= read -r key; do REDISCLI_AUTH="$REDIS_PASSWORD" redis-cli DEL "$key" >/dev/null; done'

    $dockerArgs = @(
        'compose',
        '-f', $ComposeFile,
        'exec', '-T',
        'redis',
        'sh', '-c',
        $script,
        'sh',
        $Pattern
    )

    & docker @dockerArgs

    if ($LASTEXITCODE -ne 0) {
        throw 'Could not clear local login rate-limit counters in Redis.'
    }
}

# Health check is at the origin root, not under /api/v1.
try {
    $healthResponse = Invoke-WebRequest `
        -Uri (($BaseUrl -replace '/api/v1/?$', '') + '/healthz') `
        -UseBasicParsing `
        -TimeoutSec 10

    if ([int]$healthResponse.StatusCode -ne 200) {
        throw 'API health check did not return 200.'
    }
}
catch {
    throw "API is not healthy at $BaseUrl. Start docker compose up -d first. $($_.Exception.Message)"
}

Write-Host '=== Authentication ==='

# Clear only local login rate-limit keys.
Invoke-RedisClearPattern 'rate:login-ip:*'

$u1Response = Invoke-Api `
    -Method POST `
    -Path '/auth/login' `
    -Body @{
        university_id = 'student01'
        password = $Student1Password
    }

Assert-Status 'student01 login' $u1Response 200
$u1 = Read-Json $u1Response

$u2Response = Invoke-Api `
    -Method POST `
    -Path '/auth/login' `
    -Body @{
        university_id = 'student02'
        password = $Student2Password
    }

Assert-Status 'student02 login' $u2Response 200
$u2 = Read-Json $u2Response

$aResponse = Invoke-Api `
    -Method POST `
    -Path '/auth/login' `
    -Body @{
        university_id = 'staff01'
        password = $AdminPassword
    }

Assert-Status 'staff01 login' $aResponse 200
$admin = Read-Json $aResponse

$tResponse = Invoke-Api `
    -Method POST `
    -Path '/auth/login' `
    -Body @{
        university_id = 'tech01'
        password = $TechPassword
    }

Assert-Status 'tech01 login' $tResponse 200
$tech = Read-Json $tResponse

$u1Token = $u1.access_token
$u2Token = $u2.access_token
$adminToken = $admin.access_token
$techToken = $tech.access_token

$u1Id = [string]$u1.user.user_id
$u2Id = [string]$u2.user.user_id

if (
    -not $u1Token -or
    -not $u2Token -or
    -not $adminToken -or
    -not $techToken
) {
    throw 'At least one login response did not contain an access token.'
}

Write-Host '=== Object authorization and idempotency ==='

# Clear only this local test user's create counters.
Invoke-RedisDel @(
    "rate:create-minute:$u1Id",
    "rate:create-hour:$u1Id"
)

$key = 'dast-' + [guid]::NewGuid().ToString('N')

$createBody = @{
    document_type_code = 'STUDY_CERT'
    comment = 'created by manual DAST verification'
}

$create1 = Invoke-Api `
    -Method POST `
    -Path '/applications' `
    -Token $u1Token `
    -Body $createBody `
    -IdempotencyKey $key

Assert-Status 'create application with Idempotency-Key' $create1 201

$app = Read-Json $create1
$appId = [string]$app.application_id

if (-not $appId) {
    throw 'Create response did not contain application_id.'
}

$replay = Invoke-Api `
    -Method POST `
    -Path '/applications' `
    -Token $u1Token `
    -Body $createBody `
    -IdempotencyKey $key

Assert-Status 'idempotent replay' $replay 201

$replayApp = Read-Json $replay

if ([string]$replayApp.application_id -ne $appId) {
    throw 'Idempotency replay returned a different application_id.'
}

$conflict = Invoke-Api `
    -Method POST `
    -Path '/applications' `
    -Token $u1Token `
    -IdempotencyKey $key `
    -Body @{
        document_type_code = 'GRADE_CERT'
        comment = 'different payload'
    }

Assert-Status 'same key with a different payload' $conflict 409

$own = Invoke-Api `
    -Method GET `
    -Path "/applications/$appId" `
    -Token $u1Token

Assert-Status 'owner reads own application' $own 200

$foreign = Invoke-Api `
    -Method GET `
    -Path "/applications/$appId" `
    -Token $u2Token

Assert-Status 'another USER cannot read the application (BOLA/IDOR)' $foreign 404

$massAssignment = Invoke-Api `
    -Method POST `
    -Path '/applications' `
    -Token $u1Token `
    -Body @{
        document_type_code = 'STUDY_CERT'
        comment = 'invalid owner injection'
        owner_user_id = $u2Id
        status = 'issued'
        role = 'ADMIN'
    }

Assert-Status 'mass assignment with owner/status/role fields' $massAssignment 400

$userPrivilege = Invoke-Api `
    -Method PATCH `
    -Path "/applications/$appId/status" `
    -Token $u1Token `
    -Body @{
        status = 'approved'
        reason = 'must be denied'
    }

Assert-Status 'USER cannot change application status' $userPrivilege 403

# PostgreSQL UUID text is case-insensitive.
# AAD must use canonical UUID bytes.
$upperAppId = $appId.ToUpperInvariant()

$adminReview = Invoke-Api `
    -Method PATCH `
    -Path "/applications/$upperAppId/status" `
    -Token $adminToken `
    -Body @{
        status = 'in_review'
        reason = 'uppercase UUID AAD regression test'
    }

Assert-Status 'ADMIN status transition with uppercase UUID' $adminReview 200

$adminApprove = Invoke-Api `
    -Method PATCH `
    -Path "/applications/$upperAppId/status" `
    -Token $adminToken `
    -Body @{
        status = 'approved'
        reason = 'uppercase UUID AAD regression test'
    }

Assert-Status 'ADMIN approval with uppercase UUID' $adminApprove 200

$issued = Invoke-Api `
    -Method POST `
    -Path "/applications/$upperAppId/issue" `
    -Token $adminToken `
    -Body @{
        document_title = 'DAST encryption context check'
    }

Assert-Status 'document issue with uppercase UUID' $issued 201

$techBusiness = Invoke-Api `
    -Method GET `
    -Path '/applications' `
    -Token $techToken

Assert-Status 'TECH cannot read business applications' $techBusiness 403

$techAudit = Invoke-Api `
    -Method GET `
    -Path '/audit/events' `
    -Token $techToken

Assert-Status 'TECH can read only the technical audit endpoint' $techAudit 200

$techAuditJson = Read-Json $techAudit

if ($techAuditJson.items.Count -gt 0) {
    $firstEvent = $techAuditJson.items[0]

    if (
        $firstEvent.PSObject.Properties.Name -contains 'entity_ref' -or
        $firstEvent.PSObject.Properties.Name -contains 'user_id'
    ) {
        throw 'TECH audit response contains a business/user identifier field.'
    }
}

Write-Host 'PASS  TECH audit shape contains no owner/application ID fields.'

$forged = Invoke-Api `
    -Method GET `
    -Path '/applications' `
    -Token 'not-a-real-session-token'

Assert-Status 'forged bearer token' $forged 401

$randomApplicationId = [guid]::NewGuid().ToString()

$missingIssue = Invoke-Api `
    -Method POST `
    -Path "/applications/$randomApplicationId/issue" `
    -Token $adminToken `
    -Body @{
        document_title = 'Nonexistent application'
    }

Assert-Status 'issue endpoint for nonexistent application' $missingIssue 404

# Duplicate POST without Idempotency-Key.
Invoke-RedisDel @(
    "rate:create-minute:$u2Id",
    "rate:create-hour:$u2Id"
)

$plain1 = Invoke-Api `
    -Method POST `
    -Path '/applications' `
    -Token $u2Token `
    -Body @{
        document_type_code = 'STUDY_CERT'
        comment = 'repeated without idempotency key'
    }

Assert-Status 'first POST without Idempotency-Key' $plain1 201

$plain2 = Invoke-Api `
    -Method POST `
    -Path '/applications' `
    -Token $u2Token `
    -Body @{
        document_type_code = 'STUDY_CERT'
        comment = 'repeated without idempotency key'
    }

Assert-Status 'second POST without Idempotency-Key' $plain2 201

if (
    (Read-Json $plain1).application_id -eq
    (Read-Json $plain2).application_id
) {
    throw 'Without Idempotency-Key, repeated POST unexpectedly returned the same application.'
}

Write-Host 'PASS  repeated POST without Idempotency-Key created two distinct applications (expected non-idempotent semantics).'

# Force expiry of an existing local Redis session.
& docker compose -f $ComposeFile exec -T redis sh -c `
    'REDISCLI_AUTH="$REDIS_PASSWORD" redis-cli EXPIRE "$1" 1 >/dev/null' `
    sh "session:$u2Token"

if ($LASTEXITCODE -ne 0) {
    throw 'Could not set the local test session TTL in Redis.'
}

Start-Sleep -Seconds 2

$expired = Invoke-Api `
    -Method GET `
    -Path '/applications' `
    -Token $u2Token

Assert-Status 'expired bearer token' $expired 401

Write-Host '=== Login rate limiting ==='

$rateLimited = $false

for ($i = 1; $i -le 12; $i++) {
    $badLogin = Invoke-Api `
        -Method POST `
        -Path '/auth/login' `
        -Body @{
            university_id = 'student01'
            password = 'definitely-wrong-password'
        }

    if ($badLogin.Status -eq 429) {
        $rateLimited = $true
        Write-Host "PASS  login rate limit returned HTTP 429 on attempt $i"
        break
    }

    if ($badLogin.Status -ne 401) {
        throw "Unexpected response during login rate-limit test: HTTP $($badLogin.Status). Body: $($badLogin.Body)"
    }
}

if (-not $rateLimited) {
    throw 'Login rate limit did not return HTTP 429 within 12 failed attempts.'
}

# Restore the local IP limiter after proving that it works.
Invoke-RedisClearPattern 'rate:login-ip:*'

Write-Host ''
Write-Host 'All manual DAST assertions passed. Local login rate-limit counters were cleared.'
Write-Host 'The script created a small number of local demo applications and deliberately expired student02 session.'