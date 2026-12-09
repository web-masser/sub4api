function Get-FileSha256Hex([string]$Path) {
    $sha = [Security.Cryptography.SHA256]::Create()
    $stream = [IO.File]::OpenRead($Path)
    try {
        return ([BitConverter]::ToString($sha.ComputeHash($stream))).Replace('-', '')
    } finally {
        $stream.Dispose()
        $sha.Dispose()
    }
}

function Invoke-StageRobocopy {
    param(
        [Parameter(Mandatory = $true)][string]$Source,
        [Parameter(Mandatory = $true)][string]$Destination,
        [string[]]$ExcludeDir = @()
    )
    if (!(Test-Path -LiteralPath $Source)) {
        throw "Missing copy source: $Source"
    }
    [void][IO.Directory]::CreateDirectory($Destination)
    $roboArgs = @($Source, $Destination, '/E', '/R:1', '/W:1', '/NFL', '/NDL', '/NJH', '/NJS', '/NC', '/NS', '/NP')
    if ($ExcludeDir.Count -gt 0) {
        $roboArgs += @('/XD') + $ExcludeDir
    }
    & robocopy @roboArgs | Out-Null
    if ($LASTEXITCODE -ge 8) {
        throw "robocopy failed ($LASTEXITCODE): $Source -> $Destination"
    }
    $global:LASTEXITCODE = 0
}

function Copy-Change2FARuntime {
    param([Parameter(Mandatory = $true)][string]$StageDir)

    # BUILD MACHINE ONLY. This copies the 2FA helper into the Windows zip.
    # Production servers must not contain the Desktop 2fachange checkout.
    # They run tools\change2fa next to sub4api.exe from the unpacked zip.
    $source = $env:CHANGE2FA_SOURCE
    if ([string]::IsNullOrWhiteSpace($source)) {
        $source = 'C:\Users\Administrator\Desktop\2fachange\Change-2fa-Password-GPT-Auto'
    }
    $pythonHome = $env:CHANGE2FA_PYTHON_HOME
    if ([string]::IsNullOrWhiteSpace($pythonHome)) {
        $pythonHome = 'D:\Python311'
    }
    $job = Join-Path $source 'change2fa_job.py'
    $venvSite = Join-Path $source '.venv\Lib\site-packages'
    $cacheSrc = Join-Path $source 'runtime\camoufox-cache\camoufox'
    $pythonExe = Join-Path $pythonHome 'python.exe'
    foreach ($path in @($job, $venvSite, $cacheSrc, $pythonExe)) {
        if (!(Test-Path -LiteralPath $path)) {
            throw "Cannot bundle change-2FA runtime, missing: $path"
        }
    }

    $dest = Join-Path $StageDir 'tools\change2fa'
    [void][IO.Directory]::CreateDirectory($dest)

    Get-ChildItem -LiteralPath $source -File | Where-Object {
        $_.Name -ne 'demo.mp4' -and (
            $_.Extension -in @('.py', '.js', '.txt', '.md') -or
            $_.Name -in @('LICENSE', '.setup-complete')
        )
    } | ForEach-Object {
        Copy-Item -LiteralPath $_.FullName -Destination (Join-Path $dest $_.Name) -Force
    }

    foreach ($dirName in @('chatgpt_auth', 'scripts', 'db')) {
        $from = Join-Path $source $dirName
        if (Test-Path -LiteralPath $from) {
            Invoke-StageRobocopy -Source $from -Destination (Join-Path $dest $dirName) -ExcludeDir @('__pycache__')
        }
    }

    $pyDest = Join-Path $dest 'python'
    [void][IO.Directory]::CreateDirectory($pyDest)
    foreach ($name in @('python.exe', 'pythonw.exe', 'python3.dll', 'python311.dll', 'vcruntime140.dll', 'vcruntime140_1.dll', 'LICENSE.txt')) {
        $from = Join-Path $pythonHome $name
        if (Test-Path -LiteralPath $from -PathType Leaf) {
            Copy-Item -LiteralPath $from -Destination (Join-Path $pyDest $name) -Force
        }
    }
    Invoke-StageRobocopy -Source (Join-Path $pythonHome 'DLLs') -Destination (Join-Path $pyDest 'DLLs') -ExcludeDir @('__pycache__')
    Invoke-StageRobocopy -Source (Join-Path $pythonHome 'Lib') -Destination (Join-Path $pyDest 'Lib') -ExcludeDir @('site-packages', '__pycache__')
    Invoke-StageRobocopy -Source $venvSite -Destination (Join-Path $pyDest 'Lib\site-packages') -ExcludeDir @('__pycache__', 'tests', 'test')
    Invoke-StageRobocopy -Source $cacheSrc -Destination (Join-Path $dest 'runtime\camoufox-cache\camoufox')

    $bundledPython = Join-Path $pyDest 'python.exe'
    $bundledJob = Join-Path $dest 'change2fa_job.py'
    $bundledService = Join-Path $dest 'service.py'
    foreach ($path in @($bundledPython, $bundledJob, $bundledService)) {
        if (!(Test-Path -LiteralPath $path -PathType Leaf)) {
            throw "Bundled change-2FA runtime incomplete: $path"
        }
    }

    $oldHome, $oldPath, $oldOverride = $env:PYTHONHOME, $env:PYTHONPATH, $env:WIN_PD_OVERRIDE_LOCAL_APPDATA
    try {
        $env:PYTHONHOME = $pyDest
        $env:PYTHONPATH = $dest
        $env:WIN_PD_OVERRIDE_LOCAL_APPDATA = Join-Path $dest 'runtime\camoufox-cache'
        $probe = & $bundledPython -c "import camoufox, pyotp, curl_cffi, playwright, service; print('change2fa-ok')"
        if ($LASTEXITCODE -ne 0 -or $probe -notmatch 'change2fa-ok') {
            throw "Bundled change-2FA Python import check failed"
        }
    } finally {
        $env:PYTHONHOME, $env:PYTHONPATH, $env:WIN_PD_OVERRIDE_LOCAL_APPDATA = $oldHome, $oldPath, $oldOverride
        $global:LASTEXITCODE = 0
    }
}
