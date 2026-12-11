param(
    [string]$Version = '1.1.11',
    [string]$Commit,
    [string]$GoExecutable = 'go',
    [string]$NodeExecutable = 'node',
    [string]$GojaLicensePath,
    [string]$OutputDirectory,
    [string]$StagingDirectory,
    [ValidateRange(1, 32)][int]$BuildParallelism = 2,
    [switch]$UseBuiltFrontend
)
$ErrorActionPreference = 'Stop'
# Node and Go write harmless warnings to stderr. PowerShell 7 turns that
# stream into a terminating error when ErrorActionPreference is Stop.
if ($PSVersionTable.PSVersion.Major -ge 7) {
    $PSNativeCommandUseErrorActionPreference = $false
}
if ($Version -notmatch '^[0-9]+(\.[0-9]+){2}$') { throw 'Expected a numeric release version' }
$root = (Resolve-Path (Join-Path $PSScriptRoot '../..')).Path
$backend = Join-Path $root 'backend'
$frontend = Join-Path $root 'frontend'
$buildRoot = [IO.Directory]::CreateDirectory((Join-Path $root '.cache/windows-build')).FullName
# Portable SHA256 + bundled 2FA runtime helpers. Avoids Get-FileHash, which is
# missing in some constrained packaging hosts.
. (Join-Path $PSScriptRoot 'copy-change2fa.ps1')
# Prefer the required toolchain already on disk over an older Go on PATH.
if ($GoExecutable -eq 'go') {
    $goVersion = [regex]::Match((Get-Content -LiteralPath (Join-Path $backend 'go.mod') -Raw), '(?m)^go\s+(\S+)').Groups[1].Value
    $moduleCache = $env:GOMODCACHE
    if (!$moduleCache) {
        $goPath = $env:GOPATH
        if (!$goPath) { $goPath = Join-Path ([Environment]::GetFolderPath('UserProfile')) 'go' }
        $moduleCache = Join-Path ($goPath -split ';')[0] 'pkg/mod'
    }
    $cachedGo = Join-Path $moduleCache "golang.org/toolchain@v0.0.1-go$goVersion.windows-amd64/bin/go.exe"
    if (Test-Path -LiteralPath $cachedGo -PathType Leaf) { $GoExecutable = $cachedGo }
}
$name = "sub4api_${Version}_modeltrace_v6_windows_amd64"
if (!$OutputDirectory) { $OutputDirectory = Join-Path $root 'dist' }
$dist = [IO.Directory]::CreateDirectory($OutputDirectory).FullName
$zip = Join-Path $dist "$name.zip"
if (Test-Path -LiteralPath $zip) { throw "Archive already exists: $zip" }
if (!$UseBuiltFrontend) {
    Push-Location $frontend
    try {
        # Invoke installed tools directly: no Corepack downloads, shim execution
        # policy or PATH-dependent package manager is needed to build.
        & $NodeExecutable (Join-Path $frontend 'node_modules/vitest/vitest.mjs') run src/i18n/__tests__/localeKeyCompleteness.spec.ts --maxWorkers=2 --minWorkers=1
        if ($LASTEXITCODE) { throw 'Frontend locale validation failed' }
        & $NodeExecutable (Join-Path $frontend 'node_modules/vue-tsc/bin/vue-tsc.js') -b
        if ($LASTEXITCODE) { throw 'Frontend type checking failed' }
        & $NodeExecutable (Join-Path $frontend 'node_modules/vite/bin/vite.js') build --config vite.config.ts
        if ($LASTEXITCODE) { throw 'Frontend production build failed' }
    } finally {
        Pop-Location
    }
}
if (!(Test-Path -LiteralPath (Join-Path $backend 'internal/web/dist/index.html'))) {
    throw 'Build the frontend before packaging.'
}
if (!$StagingDirectory) { $StagingDirectory = $dist }
$stage = [IO.Directory]::CreateDirectory((Join-Path $StagingDirectory "$name-$([guid]::NewGuid().ToString('N'))")).FullName
$exe = Join-Path $stage 'sub4api.exe'
$oldOS, $oldArch, $oldCGO, $oldGoTmp = $env:GOOS, $env:GOARCH, $env:CGO_ENABLED, $env:GOTMPDIR
$oldGoCache, $oldGoPath, $oldGoModCache = $env:GOCACHE, $env:GOPATH, $env:GOMODCACHE
$oldMaxProcs, $oldTmp, $oldTemp, $oldGoRoot = $env:GOMAXPROCS, $env:TMP, $env:TEMP, $env:GOROOT
Push-Location $backend
try {
    $env:GOOS = 'windows'; $env:GOARCH = 'amd64'; $env:CGO_ENABLED = '0'
    # Keep compiler scratch files out of the release and avoid system cache
    # corruption. Reuse this isolated cache on subsequent builds.
    $env:GOTMPDIR = [IO.Directory]::CreateDirectory((Join-Path $buildRoot 'tmp')).FullName
    $env:GOCACHE = [IO.Directory]::CreateDirectory((Join-Path $buildRoot 'go-cache')).FullName
    $env:TMP = $env:GOTMPDIR; $env:TEMP = $env:GOTMPDIR
    if ($env:SUB4API_BUILD_ROOT) {
        $env:GOTMPDIR = [IO.Directory]::CreateDirectory((Join-Path $env:SUB4API_BUILD_ROOT 'tmp')).FullName
        $env:GOCACHE = [IO.Directory]::CreateDirectory((Join-Path $env:SUB4API_BUILD_ROOT 'go-cache')).FullName
        $env:TMP = $env:GOTMPDIR
        $env:TEMP = $env:GOTMPDIR
    }
    $env:GOMAXPROCS = [string]$BuildParallelism
    $env:GOROOT = $null
    if (!$env:GOPATH) { $env:GOPATH = Join-Path ([Environment]::GetFolderPath('UserProfile')) 'go' }
    if (!$env:GOMODCACHE) { $env:GOMODCACHE = Join-Path $env:GOPATH 'pkg\mod' }
    $revision = 'unknown-workspace'
    if ($Commit -match '^[0-9a-fA-F]{7,40}$') {
        $revision = $Commit.Substring(0, [Math]::Min(12, $Commit.Length)) + '-workspace'
    } else {
        $git = Get-Command git -ErrorAction SilentlyContinue
        if ($git) {
            $gitRevision = & $git.Source -C $root rev-parse --short=12 HEAD
            if ($LASTEXITCODE -eq 0 -and $gitRevision) { $revision = $gitRevision.Trim() + '-workspace' }
        }
    }
    $built = [DateTime]::UtcNow.ToString('yyyy-MM-ddTHH:mm:ssZ')
    & $GoExecutable build "-p=$BuildParallelism" -mod=readonly -trimpath '-tags=embed,no_session_tickets' `
        -ldflags "-s -w -X main.Version=$Version-modeltrace-v6 -X main.Commit=$revision -X main.Date=$built -X main.BuildType=release" `
        -o $exe ./cmd/server
    if ($LASTEXITCODE -ne 0 -or !(Test-Path -LiteralPath $exe -PathType Leaf)) { throw 'Windows server build failed: no runnable executable was produced' }
} finally {
    Pop-Location
    $env:GOOS, $env:GOARCH, $env:CGO_ENABLED, $env:GOTMPDIR = $oldOS, $oldArch, $oldCGO, $oldGoTmp
    $env:GOCACHE, $env:GOPATH, $env:GOMODCACHE = $oldGoCache, $oldGoPath, $oldGoModCache
    $env:GOMAXPROCS, $env:TMP, $env:TEMP, $env:GOROOT = $oldMaxProcs, $oldTmp, $oldTemp, $oldGoRoot
}
Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'start.bat'), (Join-Path $PSScriptRoot 'README-zh-CN.txt'),
    (Join-Path $root 'LICENSE'), (Join-Path $root 'deploy/config.example.yaml'),
    (Join-Path $backend 'internal/service/modeltrace_LICENSE') -Destination $stage
Push-Location $backend
try {
    if (!$GojaLicensePath) {
        $goja = & $GoExecutable list -mod=readonly -m '-f={{.Dir}}' github.com/dop251/goja
        if ($LASTEXITCODE -or !$goja) { throw 'Could not locate Goja license' }
        $GojaLicensePath = Join-Path $goja 'LICENSE'
    }
    if (!(Test-Path -LiteralPath $GojaLicensePath)) { throw "Goja license not found: $GojaLicensePath" }
    Copy-Item -LiteralPath $GojaLicensePath -Destination (Join-Path $stage 'goja_LICENSE')
} finally { Pop-Location }
$resources = [IO.Directory]::CreateDirectory((Join-Path $stage 'resources')).FullName
Copy-Item -LiteralPath (Join-Path $backend 'resources/model-pricing') -Destination $resources -Recurse
& $exe '-version'
if ($LASTEXITCODE) { throw 'Windows executable smoke test failed' }
$bridge = Join-Path $root 'tools\cursor-sdk-bridge\cursor-sdk-bridge.exe'
if (!(Test-Path -LiteralPath $bridge -PathType Leaf)) {
    throw "Included-channel bridge missing: $bridge"
}
Copy-Item -LiteralPath $bridge -Destination (Join-Path $stage 'cursor-sdk-bridge.exe')
Copy-Change2FARuntime -StageDir $stage
Copy-Item -LiteralPath (Join-Path $root 'tools/change2fa/README.txt') -Destination (Join-Path $stage 'tools/change2fa/README.txt') -Force
Add-Type -AssemblyName System.IO.Compression.FileSystem
[IO.Compression.ZipFile]::CreateFromDirectory($stage, $zip, [IO.Compression.CompressionLevel]::Optimal, $false)
$archive = [IO.Compression.ZipFile]::OpenRead($zip)
try {
    $entry = $archive.GetEntry('sub4api.exe')
    if (!$entry -or $entry.Length -ne (Get-Item -LiteralPath $exe).Length) { throw 'Executable missing or truncated in archive' }
    foreach ($required in @('start.bat', 'README-zh-CN.txt', 'config.example.yaml', 'LICENSE', 'modeltrace_LICENSE', 'goja_LICENSE')) {
        if (!$archive.GetEntry($required)) { throw "Missing deployment file: $required" }
    }
    if (!$archive.GetEntry('cursor-sdk-bridge.exe')) { throw 'Missing deployment file: cursor-sdk-bridge.exe' }
    $entryNames = @($archive.Entries | ForEach-Object { $_.FullName.Replace('\', '/') })
    foreach ($required in @('tools/change2fa/change2fa_job.py', 'tools/change2fa/service.py', 'tools/change2fa/python/python.exe')) {
        if ($entryNames -notcontains $required) { throw "Missing deployment file: $required" }
    }
    $stream = $entry.Open()
    $sha = [Security.Cryptography.SHA256]::Create()
    try { $packedHash = [BitConverter]::ToString($sha.ComputeHash($stream)).Replace('-', '') }
    finally { $stream.Dispose(); $sha.Dispose() }
    if ($packedHash -ne (Get-FileSha256Hex -Path $exe)) { throw 'Packaged executable digest mismatch' }
} finally { $archive.Dispose() }
$zipHash = Get-FileSha256Hex -Path $zip
'Path : {0}' -f $zip
'Hash : {0}' -f $zipHash
