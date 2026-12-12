$ErrorActionPreference = 'Stop'
$mutex = [System.Threading.Mutex]::new($false, 'Global\DramaHavenDeploy')
$hasLock = $false
try {
    try { $hasLock = $mutex.WaitOne([TimeSpan]::FromMinutes(100)) }
    catch [System.Threading.AbandonedMutexException] { $hasLock = $true }
    if (-not $hasLock) { throw 'Timed out waiting for the shared DramaHaven deployment lock.' }

    $bash = Join-Path $env:ProgramFiles 'Git\bin\bash.exe'
    $cygpath = Join-Path $env:ProgramFiles 'Git\usr\bin\cygpath.exe'
    if (-not (Test-Path $bash) -or -not (Test-Path $cygpath)) { throw 'Git for Windows with Bash is required on the deployment runner.' }
    $infra = Join-Path $env:LOCALAPPDATA 'DramaHaven\infra'
    $envFile = Join-Path $infra '.env'
    $composeFile = Join-Path $infra 'compose.yaml'
    if (-not (Test-Path $envFile) -or -not (Test-Path $composeFile)) { throw 'The Docker Desktop Compose project or its private .env is missing.' }

    $env:DRAMAHAVEN_ENV_FILE = (& $cygpath -u $envFile).Trim()
    $env:DRAMAHAVEN_COMPOSE_FILE = (& $cygpath -u $composeFile).Trim()
    $env:GOPATH = Join-Path $env:RUNNER_TEMP 'dramahaven-go'
    $env:GOMODCACHE = Join-Path $env:GOPATH 'pkg\mod'
    $env:GOCACHE = Join-Path $env:RUNNER_TEMP 'dramahaven-go-build-cache'
    New-Item -ItemType Directory -Force -Path $env:GOMODCACHE, $env:GOCACHE | Out-Null

    go test -count=1 -timeout 10m ./...
    if ($LASTEXITCODE -ne 0) { throw "Provider tests failed with exit code $LASTEXITCODE." }
    go vet ./...
    if ($LASTEXITCODE -ne 0) { throw "Provider vet failed with exit code $LASTEXITCODE." }
    & $bash ./deploy-provider.sh $env:GITHUB_SHA
    if ($LASTEXITCODE -ne 0) { throw "Provider deployment failed with exit code $LASTEXITCODE." }
} finally {
    if ($hasLock) { $mutex.ReleaseMutex() }
    $mutex.Dispose()
}