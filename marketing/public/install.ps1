function Install-Fleet {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'
    $repo = 'nedanwr/fleet'

    $arch = switch ($env:PROCESSOR_ARCHITECTURE) {
        'AMD64' { 'amd64' }
        'ARM64' { 'arm64' }
        default { throw "fleet install: unsupported architecture $env:PROCESSOR_ARCHITECTURE" }
    }

    $version = $env:FLEET_VERSION
    if (-not $version) {
        $releases = Invoke-RestMethod "https://api.github.com/repos/$repo/releases?per_page=1"
        if (-not $releases) { throw "fleet install: no release found at https://github.com/$repo/releases" }
        $version = @($releases)[0].tag_name
    }

    $dir = $env:FLEET_INSTALL_DIR
    if (-not $dir) { $dir = Join-Path $env:LOCALAPPDATA 'Programs\Fleet' }
    $asset = "fleet-plane_windows_$arch.exe"
    $base = "https://github.com/$repo/releases/download/$version"

    $tmp = Join-Path ([IO.Path]::GetTempPath()) ("fleet-" + [guid]::NewGuid())
    New-Item -ItemType Directory -Path $tmp | Out-Null
    try {
        Write-Host "Downloading fleet-plane $version (windows/$arch)"
        Invoke-WebRequest "$base/$asset" -OutFile (Join-Path $tmp $asset) -UseBasicParsing
        Invoke-WebRequest "$base/SHA256SUMS" -OutFile (Join-Path $tmp 'SHA256SUMS') -UseBasicParsing

        $want = $null
        foreach ($line in Get-Content (Join-Path $tmp 'SHA256SUMS')) {
            $f = $line -split '\s+', 2
            if ($f.Count -eq 2 -and $f[1].TrimStart('*') -eq $asset) { $want = $f[0].ToLower(); break }
        }
        if (-not $want) { throw "fleet install: $asset is not listed in SHA256SUMS" }
        $got = (Get-FileHash (Join-Path $tmp $asset) -Algorithm SHA256).Hash.ToLower()
        if ($want -ne $got) { throw "fleet install: checksum mismatch for $asset (want $want, got $got)" }

        New-Item -ItemType Directory -Force -Path $dir | Out-Null
        $bin = Join-Path $dir 'fleet-plane.exe'
        Move-Item -Force (Join-Path $tmp $asset) $bin
    } finally {
        Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
    }

    $fleet = Join-Path $dir 'fleet.exe'
    if (-not (Test-Path $fleet)) {
        try { New-Item -ItemType SymbolicLink -Path $fleet -Target 'fleet-plane.exe' -ErrorAction Stop | Out-Null }
        catch { New-Item -ItemType HardLink -Path $fleet -Target $bin | Out-Null }
    }

    $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
    if (-not (($userPath -split ';') -contains $dir)) {
        [Environment]::SetEnvironmentVariable('Path', ($userPath.TrimEnd(';') + ";$dir").TrimStart(';'), 'User')
        $env:Path = "$env:Path;$dir"
        Write-Host "Added $dir to your PATH (new terminals pick it up)."
    }

    Write-Host "Installed $bin"
    & $bin version
    Write-Host ""
    Write-Host "Next, start the plane in the background (it joins your tailnet as 'fleet'):"
    Write-Host "  fleet plane service install    # in an elevated PowerShell"
    Write-Host "(or 'fleet plane serve' to run it in this window), then open"
    Write-Host "http://localhost:7700 to add machines and connect your agent."
}

Install-Fleet
