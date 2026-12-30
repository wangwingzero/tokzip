#Requires -Version 5.1
<#
    TokZip Hub watchdog (user-level, no admin required)
    - Keeps the local AI acceleration Hub (tokzip-client.exe -hub hub.json) alive.
    - Magpie's outbound proxy is socks5://127.0.0.1:10838, which is served by this Hub.
    - Monitors all resolved Hub ports (e.g. Antigravity 10828, Magpie 10838, admin 10849).
    - If any monitored port stops listening continuously past grace ticks (and HTTP /api/status fails), restart the Hub.
    - Supports both standard tokzip-client.exe and legacy tokzip-client-warmfix.exe.
    - Never touches v2rayN / xray / sing-box / mihomo / Magpie / VPN adapters.
    - To disable temporarily: create an empty file named "watchdog.disabled" in the Hub folder.
#>
param(
    [switch]$Once,
    [ValidateRange(1, 3600)][int]$IntervalSeconds = 5,
    [ValidateRange(1, 100)][int]$GraceTicks = 6,
    [string]$HubDir = (Join-Path $env:LOCALAPPDATA 'tokzip-hub'),
    [ValidateRange(1, 65535)][int]$Port = 10838,
    [ValidateRange(0, 65535)][int]$AdminPort = 10849,
    [ValidateRange(100, 10000)][int]$ConnectTimeoutMs = 3000,
    [ValidateRange(5, 120)][int]$StartGraceSeconds = 20,
    [ValidateRange(1, 300)][int]$RestartCooldownSeconds = 15,
    [ValidatePattern('(?-i)^(\s*|[1-9]\d*(B|KiB|MiB|GiB|TiB)?)$')][string]$GoMemLimit = '1536MiB',
    [ValidateScript({ $_ -le 10000 })][int]$GoGc = 50,
    [switch]$NoStart
)

$ErrorActionPreference = 'Stop'

$script:DefaultGoMemLimit = $GoMemLimit
$script:DefaultGoGc = $GoGc

$exe = Join-Path $HubDir 'tokzip-client.exe'
if (-not (Test-Path -LiteralPath $exe)) {
    $warmfixExe = Join-Path $HubDir 'tokzip-client-warmfix.exe'
    if (Test-Path -LiteralPath $warmfixExe) { $exe = $warmfixExe }
}
$manifest = Join-Path $HubDir 'hub.json'
$logFile = Join-Path $HubDir 'hub-watchdog.log'
$disableFile = Join-Path $HubDir 'watchdog.disabled'
$script:ManifestAdminPort = 0
$script:MonitorPorts = @()
$script:LastPortFailure = ''
$script:LastHealthFailure = ''
$script:LastHealthFailurePort = 0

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
    if ($FallbackPort -le 0 -or $FallbackPort -gt 65535) { return 0 }
    if (Test-Path -LiteralPath $ManifestPath) {
        try {
            $cfg = Get-Content -LiteralPath $ManifestPath -Raw -Encoding UTF8 | ConvertFrom-Json
            if ($cfg.admin_addr -match ':(\d+)\s*$') {
                $parsedPort = [int]$Matches[1]
                if ($parsedPort -eq 0) { return 0 }
                if ($parsedPort -ge 1 -and $parsedPort -le 65535) { return $parsedPort }
            }
        } catch {}
    }
    return $FallbackPort
}

function Get-ManifestMonitorPorts {
    param(
        [string]$ManifestPath = $manifest,
        [int]$FallbackPort = $Port,
        [int]$FallbackAdminPort = $AdminPort
    )
    $portSet = New-Object 'System.Collections.Generic.HashSet[int]'
    if ($FallbackPort -gt 0 -and $FallbackPort -le 65535) {
        [void]$portSet.Add($FallbackPort)
    }
    $resolvedAdmin = Get-ManifestAdminPort -ManifestPath $ManifestPath -FallbackPort $FallbackAdminPort
    if ($resolvedAdmin -gt 0 -and $resolvedAdmin -le 65535) {
        [void]$portSet.Add($resolvedAdmin)
    }
    if (Test-Path -LiteralPath $ManifestPath) {
        try {
            $cfg = Get-Content -LiteralPath $ManifestPath -Raw -Encoding UTF8 | ConvertFrom-Json
            if ($null -ne $cfg.profiles) {
                $manifestDir = Split-Path -Path $ManifestPath -Parent
                foreach ($profile in @($cfg.profiles)) {
                    if ($null -eq $profile) { continue }
                    $dataDir = [string]$profile.data_dir
                    if ([string]::IsNullOrWhiteSpace($dataDir)) { continue }
                    $resolvedDataDir = if ([IO.Path]::IsPathRooted($dataDir)) {
                        $dataDir
                    } else {
                        Join-Path $manifestDir $dataDir
                    }
                    $profileCfgPath = Join-Path $resolvedDataDir 'config.json'
                    if (-not (Test-Path -LiteralPath $profileCfgPath)) { continue }
                    try {
                        $profileCfg = Get-Content -LiteralPath $profileCfgPath -Raw -Encoding UTF8 | ConvertFrom-Json
                        $listenAddr = [string]$profileCfg.listen_addr
                        if (-not [string]::IsNullOrWhiteSpace($listenAddr) -and $listenAddr -match ':(\d+)\s*$') {
                            $p = [int]$Matches[1]
                            if ($p -gt 0 -and $p -le 65535) {
                                [void]$portSet.Add($p)
                            }
                        } elseif (([string]$profile.name) -match '(?i)antigravity') {
                            [void]$portSet.Add(10828)
                        }
                    } catch {}
                }
            }
        } catch {}
    }
    return [int[]]@($portSet | Sort-Object)
}

function Test-HubPort {
    param(
        [int]$TargetPort = $Port,
        [int]$TimeoutMs = $ConnectTimeoutMs
    )
    $script:LastPortFailure = ''
    $client = $null
    try {
        $client = New-Object System.Net.Sockets.TcpClient
        $iar = $client.BeginConnect('127.0.0.1', $TargetPort, $null, $null)
        if (-not $iar.AsyncWaitHandle.WaitOne($TimeoutMs, $false)) {
            $script:LastPortFailure = "port $TargetPort connect timeout (${TimeoutMs}ms)"
            return $false
        }
        $client.EndConnect($iar)
        return $true
    } catch {
        $msg = $_.Exception.Message
        if ($_.Exception.InnerException -and $_.Exception.InnerException.Message) {
            $msg = $_.Exception.InnerException.Message
        }
        $script:LastPortFailure = "port $TargetPort socket error: $msg"
        return $false
    } finally {
        if ($client) { try { $client.Close() } catch {} }
    }
}

function Test-HubHttpStatus {
    param(
        [int]$AdminTargetPort = $script:ManifestAdminPort,
        [int]$TimeoutMs = 3000
    )
    if ($AdminTargetPort -le 0 -or $AdminTargetPort -gt 65535) { return $false }
    $url = "http://127.0.0.1:${AdminTargetPort}/api/status"
    $resp = $null
    $reader = $null
    try {
        $req = [System.Net.HttpWebRequest]::Create($url)
        $req.Method = 'GET'
        $req.Proxy = $null
        $req.AllowAutoRedirect = $false
        $req.Timeout = [math]::Max(100, $TimeoutMs)
        $req.ReadWriteTimeout = [math]::Max(100, $TimeoutMs)
        $resp = [System.Net.HttpWebResponse]$req.GetResponse()
        if ([int]$resp.StatusCode -ne 200) { return $false }
        $stream = $resp.GetResponseStream()
        if ($null -eq $stream) { return $false }
        $reader = New-Object System.IO.StreamReader($stream, [System.Text.Encoding]::UTF8)
        $body = $reader.ReadToEnd()
        if ([string]::IsNullOrWhiteSpace($body)) { return $false }
        $data = $body | ConvertFrom-Json
        if ($null -eq $data -or $null -eq $data.PSObject.Properties['profiles'] -or $null -eq $data.profiles) {
            return $false
        }
        $profiles = @($data.profiles)
        if ($profiles.Count -eq 0) { return $false }
        foreach ($p in $profiles) {
            if ($null -eq $p) { return $false }
            if (-not [string]::IsNullOrWhiteSpace([string]$p.error)) { return $false }
            if ($null -eq $p.PSObject.Properties['stats'] -or $null -eq $p.stats) { return $false }
        }
        return $true
    } catch {
        return $false
    } finally {
        if ($reader) { try { $reader.Dispose() } catch {} }
        if ($resp) { try { $resp.Close() } catch {} }
    }
}

function Test-ShouldSkipHubKill {
    param(
        [int]$AdminTargetPort = $script:ManifestAdminPort,
        [int]$FailedPort = $script:LastHealthFailurePort,
        [int]$ConsecutiveSkips = 0,
        [int]$MaxConsecutiveSkips = 1,
        [int]$TimeoutMs = 3000
    )
    if ($ConsecutiveSkips -ge $MaxConsecutiveSkips) { return $false }
    if ($AdminTargetPort -le 0 -or $AdminTargetPort -gt 65535) { return $false }
    if (-not (Test-HubHttpStatus -AdminTargetPort $AdminTargetPort -TimeoutMs $TimeoutMs)) { return $false }
    if ($FailedPort -eq $AdminTargetPort) { return $true }
    if ($FailedPort -gt 0 -and $FailedPort -le 65535 -and (Test-HubPort -TargetPort $FailedPort -TimeoutMs $TimeoutMs)) {
        return $true
    }
    return $false
}

function Test-HubHealthy {
    param(
        [int]$AdminTargetPort = $script:ManifestAdminPort,
        [int[]]$TargetPorts = $script:MonitorPorts
    )
    $script:LastHealthFailure = ''
    $script:LastHealthFailurePort = 0
    $portsToCheck = New-Object 'System.Collections.Generic.List[int]'
    if ($null -ne $TargetPorts) {
        foreach ($p in $TargetPorts) {
            if ($p -gt 0 -and $p -le 65535 -and -not $portsToCheck.Contains([int]$p)) {
                $portsToCheck.Add([int]$p)
            }
        }
    }
    if ($portsToCheck.Count -eq 0 -and $Port -gt 0 -and $Port -le 65535) {
        $portsToCheck.Add([int]$Port)
    }
    if ($AdminTargetPort -gt 0 -and $AdminTargetPort -le 65535 -and -not $portsToCheck.Contains($AdminTargetPort)) {
        $portsToCheck.Add($AdminTargetPort)
    }
    foreach ($p in $portsToCheck) {
        if (-not (Test-HubPort -TargetPort $p)) {
            $script:LastHealthFailurePort = [int]$p
            if ([string]::IsNullOrWhiteSpace($script:LastPortFailure)) {
                $script:LastHealthFailure = "port $p probe failed"
            } else {
                $script:LastHealthFailure = $script:LastPortFailure
            }
            return $false
        }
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
        [int]$WaitSeconds = 12,
        [ValidatePattern('(?-i)^(\s*|[1-9]\d*(B|KiB|MiB|GiB|TiB)?)$')][string]$GoMemLimit = $script:DefaultGoMemLimit,
        [ValidateScript({ $_ -le 10000 })][int]$GoGc = $script:DefaultGoGc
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
    $manifestArg = '"' + $ManifestPath.Trim('"') + '"'
    $memLimitLabel = if ([string]::IsNullOrWhiteSpace($GoMemLimit)) { 'unset' } else { $GoMemLimit }
    $goGcLabel = if ($GoGc -gt 0) { [string]$GoGc } else { 'unset' }
    $oldMemLimit = $env:GOMEMLIMIT
    $oldGoGc = $env:GOGC
    try {
        if (-not [string]::IsNullOrWhiteSpace($GoMemLimit)) { $env:GOMEMLIMIT = $GoMemLimit } else { Remove-Item Env:GOMEMLIMIT -ErrorAction SilentlyContinue }
        if ($GoGc -gt 0) { $env:GOGC = [string]$GoGc } else { Remove-Item Env:GOGC -ErrorAction SilentlyContinue }
        $proc = Start-Process -FilePath $ExePath -ArgumentList @('-hub', $manifestArg) -WorkingDirectory $WorkingDir -WindowStyle Hidden -PassThru
    } finally {
        if ($null -eq $oldMemLimit) { Remove-Item Env:GOMEMLIMIT -ErrorAction SilentlyContinue } else { $env:GOMEMLIMIT = $oldMemLimit }
        if ($null -eq $oldGoGc) { Remove-Item Env:GOGC -ErrorAction SilentlyContinue } else { $env:GOGC = $oldGoGc }
    }
    Write-WLog ("[START] launched {0} -hub {1} (PID {2}) gomemlimit={3} gogc={4}" -f $exeName, $manifestName, $proc.Id, $memLimitLabel, $goGcLabel)
    $deadline = (Get-Date).AddSeconds([math]::Max(1, $WaitSeconds))
    while ((Get-Date) -lt $deadline) {
        if (Test-HubHealthy) {
            Write-WLog ("[OK] 127.0.0.1:{0} is listening (PID {1}, ports: {2})" -f $Port, $proc.Id, ($script:MonitorPorts -join ','))
            return $proc
        }
        if ($proc.PSObject.Properties['HasExited'] -and $proc.HasExited) {
            $exitCode = if ($proc.PSObject.Properties['ExitCode']) { $proc.ExitCode } else { 'unknown' }
            Write-WLog ("[ERR] launched PID {0} exited early (ExitCode {1})" -f $proc.Id, $exitCode)
            return $proc
        }
        Start-Sleep -Milliseconds 250
    }
    Write-WLog ("[WARN] launched PID {0}, monitored ports ({1}) not ready after {2}s: {3}" -f $proc.Id, ($script:MonitorPorts -join ','), $WaitSeconds, $script:LastHealthFailure)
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

$script:ManifestAdminPort = Get-ManifestAdminPort -ManifestPath $manifest -FallbackPort $AdminPort
$script:MonitorPorts = Get-ManifestMonitorPorts -ManifestPath $manifest -FallbackPort $Port -FallbackAdminPort $AdminPort

$script:IsDotSourced = ($MyInvocation.InvocationName -eq '.')
if (-not $script:IsDotSourced) {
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
    $consecutiveSkipKills = 0
    $wasDown = $false
    $lastStart = [DateTime]::MinValue
    $lastWaitLog = [DateTime]::MinValue
    $exeName = [IO.Path]::GetFileName($exe)
    $bootMemLimit = if ([string]::IsNullOrWhiteSpace($GoMemLimit)) { 'unset' } else { $GoMemLimit }
    $bootGoGc = if ($GoGc -gt 0) { [string]$GoGc } else { 'unset' }
    $portsLabel = ($script:MonitorPorts -join ',')
    Write-WLog ("[BOOT] watchdog pid={0} interval={1}s grace={2} timeout={3}ms port={4} admin={5} ports={6} exe={7} once={8} gomemlimit={9} gogc={10}" -f $PID, $IntervalSeconds, $GraceTicks, $ConnectTimeoutMs, $Port, $script:ManifestAdminPort, $portsLabel, $exeName, [bool]$Once, $bootMemLimit, $bootGoGc)

    try {
        while ($true) {
            try {
                if (Test-Path -LiteralPath $disableFile) {
                    if ($downTicks -ne -1) { Write-WLog '[DISABLED] watchdog.disabled exists, skipping checks'; $downTicks = -1 }
                } elseif (Test-HubHealthy) {
                    if ($downTicks -gt 0 -or $wasDown -or $Once) {
                        Write-WLog ("[OK] 127.0.0.1:{0} is listening (ports: {1})" -f $Port, ($script:MonitorPorts -join ','))
                    }
                    $downTicks = 0
                    $consecutiveSkipKills = 0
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
                            Write-WLog ("[DOWN] port {0} not listening and Hub process missing; restarting ({1})" -f $Port, $script:LastHealthFailure)
                            if (-not $NoStart) {
                                $lastStart = Get-Date
                                $started = Start-Hub -ExePath $exe -ManifestPath $manifest -WorkingDir $HubDir -WaitSeconds ([math]::Min($StartGraceSeconds, 12)) -GoMemLimit $script:DefaultGoMemLimit -GoGc $script:DefaultGoGc
                                if ($null -ne $started -and (Test-HubHealthy)) { $wasDown = $false }
                            }
                            $downTicks = 0
                            $consecutiveSkipKills = 0
                        }
                    } else {
                        if ($sinceStart -lt $StartGraceSeconds) {
                            if (($now - $lastWaitLog).TotalSeconds -ge 10) {
                                Write-WLog ("[WAIT] Hub PID {0} starting (within {1}s grace); ports not ready yet" -f $procs[0].ProcessId, $StartGraceSeconds)
                                $lastWaitLog = $now
                            }
                        } else {
                            $downTicks++
                            if ($downTicks -eq 1 -or $downTicks -eq 3 -or $downTicks -ge $GraceTicks) {
                                Write-WLog ("[WARN] health check failed (tick {0}/{1}): {2}" -f $downTicks, $GraceTicks, $script:LastHealthFailure)
                            }
                            if ($downTicks -ge $GraceTicks) {
                                $failureReason = $script:LastHealthFailure
                                $failedPort = $script:LastHealthFailurePort
                                if (Test-ShouldSkipHubKill -AdminTargetPort $script:ManifestAdminPort -FailedPort $failedPort -ConsecutiveSkips $consecutiveSkipKills -MaxConsecutiveSkips 1 -TimeoutMs 3000) {
                                    $consecutiveSkipKills++
                                    Write-WLog ("[WARN] TCP probe flapped ({0}) but HTTP /api/status OK (skip {1}/1); skipping kill" -f $failureReason, $consecutiveSkipKills)
                                    $downTicks = 0
                                    $wasDown = $false
                                } elseif (-not $NoStart) {
                                    $consecutiveSkipKills = 0
                                    foreach ($p in $procs) {
                                        $null = Stop-ManagedProcess -TargetPid ([int]$p.ProcessId)
                                    }
                                    Start-Sleep -Milliseconds 600
                                    $lastStart = Get-Date
                                    $started = Start-Hub -ExePath $exe -ManifestPath $manifest -WorkingDir $HubDir -WaitSeconds ([math]::Min($StartGraceSeconds, 12)) -GoMemLimit $script:DefaultGoMemLimit -GoGc $script:DefaultGoGc
                                    if ($null -ne $started -and (Test-HubHealthy)) { $wasDown = $false }
                                    $downTicks = 0
                                } else {
                                    $consecutiveSkipKills = 0
                                    Write-WLog ("[STUCK] Hub PID {0} alive but ports not listening (dry-run)" -f $procs[0].ProcessId)
                                    $downTicks = 0
                                }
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
