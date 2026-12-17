#Requires -Version 5.1
<#
    TokZip Hub watchdog (user-level, no admin required)
    - Keeps the local AI acceleration Hub (tokzip-client.exe -hub hub.json) alive.
    - Magpie's outbound proxy is socks5://127.0.0.1:10838, which is served by this Hub.
    - If 127.0.0.1:10838 (or the Hub admin port) stops listening, restart the Hub.
    - Supports both standard tokzip-client.exe and legacy tokzip-client-warmfix.exe.
    - Never touches v2rayN / xray / sing-box / mihomo / Magpie / VPN adapters.
    - To disable temporarily: create an empty file named "watchdog.disabled" in the Hub folder.
#>
param(
    [switch]$Once,
    [ValidateRange(1, 3600)][int]$IntervalSeconds = 3,
    [ValidateRange(1, 100)][int]$GraceTicks = 4,
    [string]$HubDir = (Join-Path $env:LOCALAPPDATA 'tokzip-hub'),
    [ValidateRange(1, 65535)][int]$Port = 10838,
    [ValidateRange(0, 65535)][int]$AdminPort = 10849,
    [ValidateRange(100, 10000)][int]$ConnectTimeoutMs = 1500,
    [ValidateRange(5, 120)][int]$StartGraceSeconds = 20,
    [ValidateRange(1, 300)][int]$RestartCooldownSeconds = 15,
    [switch]$NoStart
)

$ErrorActionPreference = 'Stop'

$exe = Join-Path $HubDir 'tokzip-client.exe'
if (-not (Test-Path -LiteralPath $exe)) {
    $warmfixExe = Join-Path $HubDir 'tokzip-client-warmfix.exe'
    if (Test-Path -LiteralPath $warmfixExe) { $exe = $warmfixExe }
}
$manifest = Join-Path $HubDir 'hub.json'
$logFile = Join-Path $HubDir 'hub-watchdog.log'
$disableFile = Join-Path $HubDir 'watchdog.disabled'
$script:ManifestAdminPort = 0

function Write-WLog {
    param([string]$Message)
    try {
        $line = '{0:yyyy-MM-dd HH:mm:ss} {1}' -f (Get-Date), $Message
        Add-Content -LiteralPath $logFile -Value $line -Encoding UTF8
        if ((Test-Path -LiteralPath $logFile) -and ((Get-Item -LiteralPath $logFile).Length -gt 524288)) {
            $old = $logFile + '.old'
            if (Test-Path -LiteralPath $old) { Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue }
            Move-Item -LiteralPath $logFile -Destination $old -Force -ErrorAction SilentlyContinue
        }
    } catch {}
}

function Get-ManifestAdminPort {
    param(
        [string]$ManifestPath = $manifest,
        [int]$FallbackPort = $AdminPort
    )
    if ($FallbackPort -le 0) { return 0 }
    if (Test-Path -LiteralPath $ManifestPath) {
        try {
            $cfg = Get-Content -LiteralPath $ManifestPath -Raw -Encoding UTF8 | ConvertFrom-Json
            if ($cfg.admin_addr -match ':(\d+)\s*$') { return [int]$Matches[1] }
        } catch {}
    }
    return $FallbackPort
}

function Test-HubPort {
    param(
        [int]$TargetPort = $Port,
        [int]$TimeoutMs = $ConnectTimeoutMs
    )
    $client = $null
    try {
        $client = New-Object System.Net.Sockets.TcpClient
        $iar = $client.BeginConnect('127.0.0.1', $TargetPort, $null, $null)
        if (-not $iar.AsyncWaitHandle.WaitOne($TimeoutMs, $false)) { return $false }
        $client.EndConnect($iar)
        return $true
    } catch {
        return $false
    } finally {
        if ($client) { try { $client.Close() } catch {} }
    }
}

function Test-HubHealthy {
    param([int]$AdminTargetPort = $script:ManifestAdminPort)
    if (-not (Test-HubPort -TargetPort $Port)) { return $false }
    if ($AdminTargetPort -gt 0 -and $AdminTargetPort -ne $Port -and -not (Test-HubPort -TargetPort $AdminTargetPort)) {
        return $false
    }
    return $true
}

function Get-ManagedHubProcesses {
    param(
        [string]$TargetHubDir = $HubDir,
        [string]$ManifestPath = $manifest
    )
    $names = @('tokzip-client.exe', 'tokzip-client-warmfix.exe')
    $result = @()
    try {
        $all = @(Get-CimInstance Win32_Process -Filter "Name='tokzip-client.exe' OR Name='tokzip-client-warmfix.exe'" -ErrorAction Stop)
    } catch {
        # Fail safe: unknown process state must not trigger a duplicate launch.
        return $null
    }
    $hubDirNorm = [IO.Path]::GetFullPath($TargetHubDir).TrimEnd('\','/').ToLowerInvariant()
    $manifestNorm = [IO.Path]::GetFullPath($ManifestPath).ToLowerInvariant()
    foreach ($p in $all) {
        $name = ([string]$p.Name).ToLowerInvariant()
        if ($names -notcontains $name) { continue }
        $cmd = [string]$p.CommandLine
        if ([string]::IsNullOrWhiteSpace($cmd)) { continue }
        if ($cmd -notmatch '(?i)(?:^|[\s"])--?hub(?:=|\s+)("[^"]*hub\.json"|[^\s"]*hub\.json)') { continue }
        $exePath = [string]$p.ExecutablePath
        if ($exePath) {
            try {
                $exeDir = [IO.Path]::GetDirectoryName([IO.Path]::GetFullPath($exePath)).TrimEnd('\','/').ToLowerInvariant()
                if ($exeDir -ne $hubDirNorm) { continue }
            } catch {
                if ($cmd -notmatch [regex]::Escape($ManifestPath)) { continue }
            }
        } elseif ($cmd -notmatch [regex]::Escape($ManifestPath)) {
            continue
        }
        $result += $p
    }
    return ,$result
}

function Start-Hub {
    param(
        [string]$ExePath = $exe,
        [string]$ManifestPath = $manifest,
        [string]$WorkingDir = $HubDir,
        [int]$WaitSeconds = 12
    )
    if (-not (Test-Path -LiteralPath $ExePath)) {
        Write-WLog "[ERR] missing executable: $ExePath"
        return $null
    }
    if (-not (Test-Path -LiteralPath $ManifestPath)) {
        Write-WLog "[ERR] missing manifest: $ManifestPath"
        return $null
    }
    $exeName = [IO.Path]::GetFileName($ExePath)
    $manifestName = [IO.Path]::GetFileName($ManifestPath)
    $proc = Start-Process -FilePath $ExePath -ArgumentList @('-hub', $ManifestPath) -WorkingDirectory $WorkingDir -WindowStyle Hidden -PassThru
    Write-WLog ("[START] launched {0} -hub {1} (PID {2})" -f $exeName, $manifestName, $proc.Id)
    $deadline = (Get-Date).AddSeconds([math]::Max(1, $WaitSeconds))
    while ((Get-Date) -lt $deadline) {
        if (Test-HubHealthy) {
            Write-WLog ("[OK] 127.0.0.1:{0} is listening (PID {1})" -f $Port, $proc.Id)
            return $proc
        }
        Start-Sleep -Milliseconds 250
    }
    Write-WLog ("[WARN] launched PID {0}, port {1} not ready after {2}s" -f $proc.Id, $Port, $WaitSeconds)
    return $proc
}

function Stop-ManagedProcess {
    param([int]$TargetPid)
    try {
        $live = Get-Process -Id $TargetPid -ErrorAction Stop
        $allowed = @('tokzip-client', 'tokzip-client-warmfix')
        if ($allowed -notcontains $live.ProcessName.ToLowerInvariant()) {
            Write-WLog ("[WARN] refusing to stop non-Hub process PID {0} ({1})" -f $TargetPid, $live.ProcessName)
            return $false
        }
        Write-WLog ("[STUCK] Hub PID {0} ({1}) alive but ports not listening; restarting Hub only" -f $TargetPid, $live.ProcessName)
        Stop-Process -Id $TargetPid -Force -ErrorAction Stop
        $deadline = (Get-Date).AddSeconds(5)
        while ((Get-Date) -lt $deadline) {
            if (-not (Get-Process -Id $TargetPid -ErrorAction SilentlyContinue)) { return $true }
            Start-Sleep -Milliseconds 100
        }
        Write-WLog ("[WARN] Hub PID {0} still exiting after 5s" -f $TargetPid)
        return $false
    } catch {
        if (-not (Get-Process -Id $TargetPid -ErrorAction SilentlyContinue)) { return $true }
        Write-WLog ("[WARN] failed to stop Hub PID {0}: {1}" -f $TargetPid, $_.Exception.Message)
        return $false
    }
}

$script:IsDotSourced = ($MyInvocation.InvocationName -eq '.')
if (-not $script:IsDotSourced) {
    $script:ManifestAdminPort = Get-ManifestAdminPort -ManifestPath $manifest -FallbackPort $AdminPort

    # Single instance per user session (loop mode only)
    $mutex = $null
    if (-not $Once) {
        $dirKey = [IO.Path]::GetFullPath($HubDir).TrimEnd('\','/').ToLowerInvariant()
        $defaultKey = [IO.Path]::GetFullPath((Join-Path $env:LOCALAPPDATA 'tokzip-hub')).TrimEnd('\','/').ToLowerInvariant()
        $mutexName = if ($dirKey -eq $defaultKey) {
            'Local\TokZipHubWatchdog'
        } else {
            $sha = [System.Security.Cryptography.SHA256]::Create()
            try {
                $hash = [BitConverter]::ToString($sha.ComputeHash([Text.Encoding]::UTF8.GetBytes($dirKey))).Replace('-', '').Substring(0, 12)
            } finally {
                $sha.Dispose()
            }
            "Local\TokZipHubWatchdog-$hash"
        }
        $mutex = New-Object System.Threading.Mutex($false, $mutexName)
        $owned = $false
        try {
            $owned = $mutex.WaitOne(0, $false)
        } catch {
            try { $owned = $mutex.WaitOne(0, $false) } catch { $owned = $false }
        }
        if (-not $owned) { exit 0 }
    }

    $downTicks = 0
    $wasDown = $false
    $lastStart = [DateTime]::MinValue
    $lastWaitLog = [DateTime]::MinValue
    $exeName = [IO.Path]::GetFileName($exe)
    Write-WLog ("[BOOT] watchdog pid={0} interval={1}s grace={2} port={3} admin={4} exe={5} once={6}" -f $PID, $IntervalSeconds, $GraceTicks, $Port, $script:ManifestAdminPort, $exeName, [bool]$Once)

    try {
        while ($true) {
            try {
                if (Test-Path -LiteralPath $disableFile) {
                    if ($downTicks -ne -1) { Write-WLog '[DISABLED] watchdog.disabled exists, skipping checks'; $downTicks = -1 }
                } elseif (Test-HubHealthy) {
                    if ($downTicks -gt 0 -or $wasDown -or $Once) {
                        Write-WLog ("[OK] 127.0.0.1:{0} is listening" -f $Port)
                    }
                    $downTicks = 0
                    $wasDown = $false
                } else {
                    $wasDown = $true
                    if ($downTicks -lt 0) { $downTicks = 0 }
                    $now = Get-Date
                    $sinceStart = if ($lastStart -eq [DateTime]::MinValue) { [double]::PositiveInfinity } else { ($now - $lastStart).TotalSeconds }
                    $procs = Get-ManagedHubProcesses -TargetHubDir $HubDir -ManifestPath $manifest
                    if ($null -eq $procs) {
                        if (($now - $lastWaitLog).TotalSeconds -ge 30) {
                            Write-WLog '[WARN] unable to enumerate Hub processes; skipping restart (fail-safe)'
                            $lastWaitLog = $now
                        }
                    } elseif ($procs.Count -eq 0) {
                        if ($sinceStart -lt $StartGraceSeconds) {
                            if (($now - $lastWaitLog).TotalSeconds -ge 10) {
                                Write-WLog ("[WAIT] Hub starting (within {0}s grace); port {1} not ready yet" -f $StartGraceSeconds, $Port)
                                $lastWaitLog = $now
                            }
                        } elseif ($sinceStart -lt $RestartCooldownSeconds) {
                            if (($now - $lastWaitLog).TotalSeconds -ge 10) {
                                Write-WLog ("[COOLDOWN] restart cooldown active ({0}s); skipping launch" -f $RestartCooldownSeconds)
                                $lastWaitLog = $now
                            }
                        } else {
                            Write-WLog ("[DOWN] port {0} not listening and Hub process missing; restarting" -f $Port)
                            if (-not $NoStart) {
                                $lastStart = Get-Date
                                $started = Start-Hub -ExePath $exe -ManifestPath $manifest -WorkingDir $HubDir -WaitSeconds ([math]::Min($StartGraceSeconds, 12))
                                if ($null -ne $started -and (Test-HubHealthy)) { $wasDown = $false }
                            }
                            $downTicks = 0
                        }
                    } else {
                        if ($sinceStart -lt $StartGraceSeconds) {
                            if (($now - $lastWaitLog).TotalSeconds -ge 10) {
                                Write-WLog ("[WAIT] Hub PID {0} starting (within {1}s grace); ports not ready yet" -f $procs[0].ProcessId, $StartGraceSeconds)
                                $lastWaitLog = $now
                            }
                        } else {
                            $downTicks++
                            if ($downTicks -ge $GraceTicks) {
                                if (-not $NoStart) {
                                    foreach ($p in $procs) {
                                        $null = Stop-ManagedProcess -TargetPid ([int]$p.ProcessId)
                                    }
                                    Start-Sleep -Milliseconds 600
                                    $lastStart = Get-Date
                                    $started = Start-Hub -ExePath $exe -ManifestPath $manifest -WorkingDir $HubDir -WaitSeconds ([math]::Min($StartGraceSeconds, 12))
                                    if ($null -ne $started -and (Test-HubHealthy)) { $wasDown = $false }
                                } else {
                                    Write-WLog ("[STUCK] Hub PID {0} alive but ports not listening (dry-run)" -f $procs[0].ProcessId)
                                }
                                $downTicks = 0
                            }
                        }
                    }
                }
            } catch {
                Write-WLog ("[ERR] watchdog check failed: {0}" -f $_.Exception.Message)
            }
            if ($Once) { break }
            Start-Sleep -Seconds $IntervalSeconds
        }
    } finally {
        if ($mutex) {
            try { $mutex.ReleaseMutex() } catch {}
            try { $mutex.Close() } catch {}
        }
    }
}
