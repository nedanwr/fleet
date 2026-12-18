function Install-Fleet {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'
    $repo = 'nedanwr/fleet'

    # The machine's architecture: an x64 PowerShell on ARM64 reports AMD64 in $env.
    $machine = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment').PROCESSOR_ARCHITECTURE
    $arch = switch ($machine) {
        'AMD64' { 'amd64' }
        'ARM64' { 'arm64' }
        default { throw "fleet install: unsupported architecture $machine" }
    }

    $dir = $env:FLEET_INSTALL_DIR
    if (-not $dir) { $dir = Join-Path $env:LOCALAPPDATA 'Programs\Fleet' }
    $asset = "fleet-plane_windows_$arch.exe"

    $version = $env:FLEET_VERSION
    if (-not $version) {
        # The newest release with this platform's plane: releases may carry
        # only node binaries. Pre-releases count only with
        # FLEET_PRERELEASE=1 (empty, 0, false or no is off), or while no
        # full release has the plane, so page through them all before
        # falling back to one.
        $pre = $env:FLEET_PRERELEASE -notmatch '^(0|false|no)?$'
        $isPre = { param($r) $r.prerelease -or ($r.tag_name -like '*-*') }
        $releases = @()
        $pick = $null
        for ($page = 1; $page -le 10; $page++) {
            $resp = Invoke-RestMethod "https://api.github.com/repos/$repo/releases?per_page=100&page=$page"
            $batch = @($resp | Where-Object { $_ })
            $releases += @($batch | Where-Object { -not $_.draft -and (@($_.assets | ForEach-Object { $_.name }) -contains $asset) })
            $pick = $releases | Where-Object { $pre -or -not (& $isPre $_) } | Select-Object -First 1
            if ($pick -or $batch.Count -lt 100) { break }
        }
        if (-not $pick) { $pick = $releases | Select-Object -First 1 }
        if (-not $pick) { throw "fleet install: no release with $asset found at https://github.com/$repo/releases" }
        $version = $pick.tag_name
    }
    $base = "https://github.com/$repo/releases/download/$version"

    # Whether to (re)start the plane as a background service; registering
    # the task needs an elevated PowerShell.
    $why = $null
    if ($env:FLEET_NO_SERVICE) {
        $why = 'FLEET_NO_SERVICE is set'
    } elseif (-not ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
        $why = 'this PowerShell is not elevated'
    }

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

        # A full path: the symlink's target below must not be relative.
        $dir = (New-Item -ItemType Directory -Force -Path $dir).FullName
        $bin = Join-Path $dir 'fleet-plane.exe'
        # Stop the plane's service, but only when it is started again below.
        if (-not $why -and (Test-Path -LiteralPath $bin)) {
            # A missing task writes to stderr, which Windows PowerShell 5.1
            # turns into a terminating error under 'Stop'.
            $prevEap = $ErrorActionPreference
            $ErrorActionPreference = 'Continue'
            # The service installer names the task per account, by SID.
            $sid = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
            try { & schtasks /End /TN "\Fleet\$sid\fleet-plane" 2>&1 | Out-Null }
            finally { $ErrorActionPreference = $prevEap }
            for ($i = 0; $i -lt 20; $i++) {
                if (-not (Get-Process -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $bin })) { break }
                Start-Sleep -Milliseconds 500
            }
        }
        # Windows cannot overwrite a running binary but can rename it: move
        # the old one aside, to a name the plane deletes when it next starts
        # (RemoveAside in internal/install/binary.go).
        $old = $null
        try {
            if (Test-Path -LiteralPath $bin) {
                $aside = "$bin.old"
                Remove-Item -Force -LiteralPath $aside -ErrorAction SilentlyContinue
                if (Test-Path -LiteralPath $aside) { $aside = "$bin.old-$([DateTime]::UtcNow.Ticks)" }
                Move-Item -LiteralPath $bin -Destination $aside
                $old = $aside
            }
            Move-Item -Force (Join-Path $tmp $asset) $bin
        } catch {
            if ($old) { Move-Item -LiteralPath $old -Destination $bin }
            throw "fleet install: could not replace $bin ($_)"
        }
        # Stays if a plane is still running it.
        if ($old) { Remove-Item -Force -LiteralPath $old -ErrorAction SilentlyContinue }
    } finally {
        Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
    }

    $fleet = Join-Path $dir 'fleet.exe'
    if (-not (Test-Path -LiteralPath $fleet)) {
        # mklink takes both paths literally; New-Item's -Target reads [ and ]
        # differently in each PowerShell version. cmd expands the variable
        # once, so % in a path stays, and the quotes keep & and ^ literal.
        $env:FLEET_MKLINK = "mklink ""$fleet"" ""$bin"" >nul 2>&1 || mklink /H ""$fleet"" ""$bin"" 2>&1"
        $out = & { $PSNativeCommandUseErrorActionPreference = $false; & $env:ComSpec /d /v:off /c %FLEET_MKLINK% }
        $code = $global:LASTEXITCODE
        Remove-Item Env:FLEET_MKLINK
        if ($code) { throw "fleet install: could not link $fleet to $bin ($out)" }
    }

    # [string]: an account may have no user Path at all.
    $userPath = [string][Environment]::GetEnvironmentVariable('Path', 'User')
    if (-not (($userPath -split ';') -contains $dir)) {
        [Environment]::SetEnvironmentVariable('Path', ($userPath.TrimEnd(';') + ";$dir").TrimStart(';'), 'User')
        $env:Path = "$env:Path;$dir"
        Write-Host "Added $dir to your PATH (new terminals pick it up)."
    }

    Write-Host "Installed $bin"
    & $bin version

    # Run the plane as a background service: installed on a first install,
    # restarted on the new binary (keeping its flags) on an upgrade.
    Write-Host ""
    if (-not $why) {
        Write-Host "Starting the plane in the background (it joins your tailnet as 'fleet')."
        # It writes progress to stderr, which 5.1 turns into a terminating
        # error under 'Stop' when output is redirected.
        $ErrorActionPreference = 'Continue'
        $global:LASTEXITCODE = 1  # stays if the binary can't start
        & $bin service install
        if ($LASTEXITCODE -eq 0) {
            Write-Host ""
            Write-Host "Open http://localhost:7700 to add machines and connect your agent."
        } else {
            Write-Host ""
            Write-Host "The plane is not running yet; see above, and check it with 'fleet plane service status'."
        }
        return
    }
    Write-Host "Not starting the plane: $why. Start it with:"
    Write-Host "  fleet plane service install    # in an elevated PowerShell; in the background, at logon or boot"
    Write-Host "  fleet plane serve              # or in this window"
    Write-Host "then open http://localhost:7700 to add machines and connect your agent."
    Write-Host "A plane that is already running stays on its previous version until it is restarted that way."
}

Install-Fleet
