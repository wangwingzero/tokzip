#Requires -Version 5.1
$ErrorActionPreference = 'Stop'
$source = Join-Path $PSScriptRoot 'monitor.ps1'
$parseErrors = $null
$tree = [System.Management.Automation.Language.Parser]::ParseFile($source, [ref]$null, [ref]$parseErrors)
if ($parseErrors) { throw $parseErrors[0] }
foreach ($statement in $tree.EndBlock.Statements) {
    if ($statement -is [System.Management.Automation.Language.FunctionDefinitionAst]) {
        . ([scriptblock]::Create($statement.Extent.Text))
    }
}

function Assert-Check {
    param([bool]$Condition, [string]$Description)
    if (-not $Condition) { throw $Description }
    $script:Checks++
}

function Test-Path {
    param($LiteralPath)
    if ($script:LauncherAbsent -and $LiteralPath -eq $LaunchExe) { return $false }
    return $LiteralPath -in $ClientCfg,$ClientExe,$LaunchExe,$TargetExe
}
function Get-Content { return $script:ConfigJson }
function Get-NetTCPConnection {
    param($State)
    if ($script:LookupFails) { throw 'Listener lookup unavailable' }
    if ($State -eq 'Listen') { return $script:Listeners }
    if ($State -eq 'Established') { return $script:Connections }
}
function Get-CimInstance { return $script:Clients }
function Get-Process {
    param($Name)
    $script:DesktopLookups++
    return $script:DesktopProcesses | Where-Object { $_.ProcessName -in $Name }
}
function Get-ConsoleSize { return [pscustomobject]@{ Width = 120; Height = 35 } }
function Write-Host { param($Object) $script:Screen += "$Object`n" }
function Invoke-DetachedProcess {
    param($CommandLine, $WorkingDirectory)
    $script:Launches++
    if (-not $script:AllowColdStart) { throw 'Unexpected client startup' }
    $script:ColdStart = $CommandLine
    if ($script:UseFallback) { return 0 }
    $script:Clients += [pscustomobject]@{ ProcessId = 101; Name = 'tokzip-client.exe'; ExecutablePath = $ClientExe; CommandLine = $CommandLine }
    $script:Listeners = $script:ReadyListeners
    return 101
}
function Invoke-WebRequest {
    param($Uri, $MaximumRedirection)
    $script:Requests++
    if ($script:DashboardUnavailable) { throw 'Dashboard unavailable' }
    if ($Uri -ne "$AdminUrl/" -or $MaximumRedirection -ne 0) { throw 'Unexpected browser request' }
    return [pscustomobject]@{ StatusCode = 200 }
}
function Invoke-RestMethod {
    param($Uri, $Method, $MaximumRedirection)
    $script:Requests++
    if ($MaximumRedirection -ne 0) { throw 'Redirects must be disabled' }
    if ($Uri -eq "$AdminUrl/stats?limit=200") {
        if ($script:StatsUnavailable) { throw 'Stats unavailable' }
        return $script:Response
    }
    if ($Uri -like "$AdminUrl/mode?set=*" -and $Method -eq 'Post') {
        $script:Posts++
        return [pscustomobject]@{ effective_mode = 'bypass'; override = 'auto' }
    }
    throw 'Unexpected API request'
}
function Start-Process {
    param($FilePath, $ArgumentList, $WorkingDirectory, $WindowStyle, [switch]$PassThru)
    $script:Launches++
    $script:LastLaunch = "$FilePath $($ArgumentList -join ' ')"
    if ($FilePath -eq "$AdminUrl/") { $script:OpenedUrl = $FilePath; return }
    if ($FilePath -eq $ClientExe -and $script:AllowColdStart -and $script:UseFallback) {
        $script:Clients += [pscustomobject]@{ ProcessId = 101; Name = 'tokzip-client.exe'; ExecutablePath = $ClientExe; CommandLine = $script:LastLaunch }
        $script:Listeners = $script:ReadyListeners
        return [pscustomobject]@{ Id = 101 }
    }
    if ($FilePath -ne $LaunchExe -or $WindowStyle -ne 'Hidden' -or -not $PassThru) { throw 'Unexpected launch' }
    $process = [pscustomobject]@{ ExitCode = $script:ExitCode; Handle = 1 }
    $process | Add-Member ScriptMethod WaitForExit { return -not $script:Timeout }
    $process | Add-Member ScriptMethod Dispose {}
    return $process
}

function Test-StartupTimeout {
    param([string]$ExpectedLog)
    $clock = [pscustomobject]@{ Time = [datetime]'2026-01-01' }
    function Get-Date {
        param([string]$Format)
        $clock.Time = $clock.Time.AddSeconds(5)
        if ($Format) { return $clock.Time.ToString($Format) }
        return $clock.Time
    }
    function Invoke-DetachedProcess { return 101 }
    Assert-Check (-not (Ensure-TokZipClientOnline) -and $script:RecentEvents[-1].EndsWith(" $ExpectedLog")) "Timeout must point to $ExpectedLog"
}

$script:Checks = $script:Launches = $script:Requests = $script:Posts = 0
$script:Listeners = @()
$script:Clients = @()
$script:DesktopProcesses = @()
$script:Connections = @()
$script:RecentEvents = New-Object System.Collections.Generic.List[string]
$script:ReqHistory = New-Object System.Collections.Generic.List[object]
$script:SeenReqKeys = @{}
$script:LastClientUptime = -1
$record = [pscustomobject]@{ time = '12:00:00'; path = '/responses'; reused_chunks = 1; raw_bytes = 100; wire_bytes = 25 }
$script:Response = [pscustomobject]@{
    started_at = 'session-1'; uptime_sec = 12; total_requests = 1; recent = @($record)
    effective_mode = 'broadband-dedup'; mode = [pscustomobject]@{ effective_mode = 'bypass'; override = 'auto' }
    warm_requests = 0; warm_saved_percent = 0
}
Update-RequestHistory $script:Response
Update-RequestHistory $script:Response
Assert-Check ($script:ReqHistory.Count -eq 1) 'Repeated polls must not duplicate requests'
$script:LastVpsChecks = @('stale')
$script:DetailScrollOffset = 5
Update-RequestHistory ([pscustomobject]@{ started_at = 'session-2'; uptime_sec = 20 })
Assert-Check ($script:ReqHistory.Count -eq 0 -and $script:SeenReqKeys.Count -eq 0) 'New started_at must invalidate history even when uptime grows'
Assert-Check ($script:LastVpsChecks.Count -eq 0 -and $script:DetailScrollOffset -eq 0) 'New session must clear probe results and scroll position'
Update-RequestHistory ([pscustomobject]@{ uptime_sec = 21; recent = @($record) })
Assert-Check ((Format-WarmSummary $script:Response) -eq '--(0)') 'Explicit zero warm count must override local history'
$script:ReqHistory.Add([pscustomobject]@{ time = '12:00:01'; path = '/v1/usage'; reused_chunks = 1; raw_bytes = 0; wire_bytes = 55605; header_dedup_hit = $true })
Assert-Check ((Format-WarmSummary ([pscustomobject]@{})) -match '75[.,]0%\(1\)') 'Missing warm fields must fall back to history'
Assert-Check ((Format-WarmSummary ([pscustomobject]@{ warm_requests = 492; warm_raw_bytes = 0; warm_wire_bytes = 55605; warm_saved_percent = 0; header_dedup_hits = 492 })) -eq '--(0)') 'Legacy header-only warm metrics must not report 0 percent as body warm cache'
Assert-Check ((Format-WarmSummary ([pscustomobject]@{ warm_requests = 492; warm_raw_bytes = 0; warm_saved_percent = 0 })) -eq '--(0)') 'Zero warm_raw_bytes must not report 0 percent even without warm_wire_bytes'
Assert-Check ((Format-WarmSummary ([pscustomobject]@{ warm_requests = 10; warm_saved_percent = 0 })) -match '0[.,]0%\(10\)') 'Zero savings must remain zero'
Assert-Check ((Format-WarmSummary ([pscustomobject]@{ warm_requests = 2; warm_raw_bytes = 200; warm_wire_bytes = 100 })) -match '50[.,]0%\(2\)') 'Use cumulative bytes when percent is absent'
# Header-only relayed record (new reused_chunks=0 shape) must not depress or make cold first-round savings negative.
$script:ReqHistory.Add([pscustomobject]@{ time = '12:00:02'; path = '/v1/usage'; reused_chunks = 0; new_chunks = 0; raw_bytes = 0; wire_bytes = 55605; via = 'relay:hk'; header_dedup_hit = $true })
$script:ReqHistory.Add([pscustomobject]@{ time = '12:00:03'; path = '/v1/messages'; reused_chunks = 0; new_chunks = 2; raw_bytes = 100; wire_bytes = 25; via = 'relay:hk' })
$coldLine = Build-DetailRowLine -Rec $script:ReqHistory[2]
Assert-Check ($coldLine.Segments[0].Text -match '0/0H') 'Header-only dedup record should render H marker in detail row'
Assert-Check ((Format-ColdSummary) -match '首轮75[.,]0%') 'Header-only relayed requests must not depress cold first-round savings'
$script:ReqHistory.Add([pscustomobject]@{ time = '12:00:04'; path = '/v1/messages'; reused_chunks = 0; new_chunks = 2; raw_bytes = 100; wire_bytes = 250; via = 'relay:hk' })
Assert-Check ((Format-ColdSummary) -match '首轮0[.,]0%') 'Negative cold savings must be clamped to 0 percent'
Update-RequestHistory ([pscustomobject]@{ uptime_sec = 1 })
Assert-Check ($script:ReqHistory.Count -eq 0) 'Uptime rollback must invalidate legacy history'

$DataDir = 'C:\Sample Data\TokZip'
$DefaultDataDir = 'C:\Sample Data\Default'
$ClientExe = "$DataDir\tokzip-client.exe"
$ClientCfg = "$DataDir\config.json"
$LaunchExe = "$DataDir\tokzip-launch.exe"
$TargetExe = ''
$script:ConfigJson = '{"listen_addr":"127.0.0.2:22001","admin_addr":"127.0.0.1:22002"}'
$script:RequestedAdminUrl = 'http://127.0.0.1:22003/'
Load-ConfigPorts
Assert-Check ($AdminUrl -eq 'http://127.0.0.1:22003') 'Explicit AdminUrl must take precedence'
Assert-Check ((Get-TokZipClientState).Status -ne 'Idle') 'An override conflicting with config cannot authorize startup'
$script:RequestedAdminUrl = ''
Load-ConfigPorts
Assert-Check ($AdminUrl -eq 'http://127.0.0.1:22002' -and $script:ListenPort -eq 22001) 'Configured addresses must replace defaults'
Assert-Check ((Get-TokZipClientState).Status -eq 'Idle') 'Valid configuration and free ports permit cold startup'
$otherClient = [pscustomobject]@{ ProcessId = 102; Name = 'tokzip-client.exe'; ExecutablePath = 'C:\Other\tokzip-client.exe'; CommandLine = 'C:\Other\tokzip-client.exe -config C:\Other\config.json -data-dir C:\Other' }
$script:Clients = @($otherClient)
Assert-Check ((Get-TokZipClientState).Status -eq 'Idle') 'Another known profile must not block a separate cold start'
$otherClient.CommandLine = ('C:\Other\tokzip-client.exe -config "{0}"' -f $ClientCfg)
Assert-Check ((Get-TokZipClientState).Status -eq 'Blocked') 'A config shared with another process must block startup'
$otherClient.CommandLine = ('C:\Other\tokzip-client.exe -config C:\Other\config.json -data-dir "{0}"' -f $DataDir)
Assert-Check ((Get-TokZipClientState).Status -eq 'Blocked') 'A data directory shared with another process must block startup'
$otherClient.CommandLine = 'C:\Other\tokzip-client.exe -config .\config.json'
Assert-Check ((Get-TokZipClientState).Status -eq 'Blocked') 'Unknown relative paths must not permit startup'
$otherClient.CommandLine = 'C:\Other\tokzip-client.exe -config C:\Other\config.json -config C:\Other\second.json'
Assert-Check ((Get-TokZipClientState).Status -eq 'Blocked') 'Duplicate config arguments must block startup'
$otherClient.CommandLine = $null
Assert-Check ((Get-TokZipClientState).Status -eq 'Blocked') 'Missing process command line must block startup'
$otherClient.CommandLine = 'C:\Other\tokzip-client.exe -config C:\Other\config.json'
$otherClient.ExecutablePath = $ClientExe
Assert-Check ((Get-TokZipClientState).Status -eq 'Blocked') 'Shared executable directory must block startup'
$otherClient.ExecutablePath = 'C:\Other\tokzip-client.exe'
Assert-Check ((Get-TokZipClientState).Status -eq 'Idle') 'An unrelated config-only instance must not block cold start in another directory'
$script:Clients = @()
$mutexName = Get-MonitorMutexName $DataDir
Assert-Check ($mutexName -ne (Get-MonitorMutexName 'C:\Other') -and $mutexName -eq (Get-MonitorMutexName 'c:\sample data\tokzip\')) 'Monitor lock must identify the profile, not case or trailing separators'
$Once = $true
$null = Ensure-TokZipClientOnline
Assert-Check ($script:Launches -eq 0) 'Once must not start a client'
$Once = $false
$NoAutoStart = $true
$null = Ensure-TokZipClientOnline
Assert-Check ($script:Launches -eq 0) 'NoAutoStart must not start a client'
$NoAutoStart = $false
$script:LookupFails = $true
Assert-Check ((Get-TokZipClientState).Status -ne 'Idle') 'Listener lookup failure must not be interpreted as free ports'
$script:LookupFails = $false
$script:Clients = @([pscustomobject]@{ ProcessId = 101; Name = 'agy-wan-client.exe'; ExecutablePath = 'C:\Sample Data\agy-wan-client.exe'; CommandLine = '' })
$script:Listeners = @([pscustomobject]@{ LocalPort = 22001; LocalAddress = '127.0.0.2'; OwningProcess = 101 })
Assert-Check ((Get-TokZipClientState).Status -eq 'Blocked') 'A partial listener pair must block control'
$script:Listeners += [pscustomobject]@{ LocalPort = 22002; LocalAddress = '127.0.0.1'; OwningProcess = 102 }
Assert-Check ((Get-TokZipClientState).Status -eq 'Blocked') 'Split listener ownership must block control'
$script:Listeners[1].OwningProcess = 101
$null = Ensure-TokZipClientOnline
Invoke-LaunchTargetHotkey
Set-MonitorMode 'auto'
Invoke-RelayHealthProbe
$null = Invoke-OpenWebDashboardHotkey
Assert-Check ($script:Requests -eq 0 -and $script:Launches -eq 0) 'AGY listeners must not receive requests or cause launches'
$Once = $true
$script:Screen = ''
Render-MonitorDashboard
Assert-Check ($script:Screen -match '只读' -and $script:Screen -notmatch '在线\(PID') 'Foreign ownership must show a read-only notice, not a successful connection'
$Once = $false
$script:Clients[0].Name = 'tokzip-client.exe'
$script:Clients[0].ExecutablePath = $ClientExe
$script:Clients[0].CommandLine = 'tokzip-client.exe -config C:\Other\config.json'
$null = Get-MonitorStats
Assert-Check (-not (Test-TokZipControl)) 'Wrong config path must block control'
$script:Clients[0].CommandLine = ('"{0}" -config "{1}"' -f $ClientExe,$ClientCfg)
$null = Get-MonitorStats
Assert-Check ($script:ClientState.Status -eq 'ReadOnly' -and -not (Test-TokZipControl)) 'A non-default TokZip process with config alone must be read-only'
$Once = $true
$script:Screen = ''
$beforeRequests = $script:Requests
Render-MonitorDashboard
Assert-Check ($script:Screen -match '只读' -and $script:Screen -match 'broadband-dedup' -and $script:Requests -eq $beforeRequests + 1) 'Once still displays read-only stats for config-only TokZip'
$Once = $false
Set-MonitorMode 'auto'
Invoke-LaunchTargetHotkey
Invoke-RelayHealthProbe
$null = Invoke-OpenWebDashboardHotkey
Assert-Check ($script:Posts -eq 0 -and $script:Launches -eq 0 -and $script:Requests -eq $beforeRequests + 1) 'Config-only TokZip cannot post modes, launch targets, check relays or open dashboard'
Assert-Check (-not (Ensure-TokZipClientOnline) -and $script:Launches -eq 0) 'Read-only owner must not trigger cold startup'
foreach ($runtimeArgument in @('-data-dir C:\Other', '-data-dir .\relative', '-data-dir', ('-data-dir "{0}" -data-dir "{0}"' -f $DataDir), ('-data-dir "{0}" --data-dir=C:\Other' -f $DataDir), ('-- -data-dir "{0}"' -f $DataDir))) {
    $script:Clients[0].CommandLine = ('"{0}" -config "{1}" {2}' -f $ClientExe,$ClientCfg,$runtimeArgument)
    Assert-Check ((Get-TokZipClientState).Status -eq 'ReadOnly') "A conflicting or ambiguous runtime directory must be read-only: $runtimeArgument"
}
$script:Clients[0].CommandLine = ('"{0}" -config "{1}" -data-dir "{2}"' -f $ClientExe,$ClientCfg,$DataDir)
$null = Get-MonitorStats
Assert-Check (Test-TokZipControl) 'Both listeners and configured instance should enable controls'
$script:Connections = @(
    [pscustomobject]@{ OwningProcess = 501; RemoteAddress = '127.0.0.2'; RemotePort = 22001 }
    [pscustomobject]@{ OwningProcess = 501; RemoteAddress = '127.0.0.3'; RemotePort = 22001 }
    [pscustomobject]@{ OwningProcess = 502; RemoteAddress = '127.0.0.2'; RemotePort = 22001 }
    [pscustomobject]@{ OwningProcess = 501; RemoteAddress = '192.0.2.1'; RemotePort = 22001 }
    [pscustomobject]@{ OwningProcess = 501; RemoteAddress = '192.0.2.2'; RemotePort = 10808 }
    [pscustomobject]@{ OwningProcess = 501; RemoteAddress = '::ffff:127.0.0.1'; RemotePort = 10808 }
)
foreach ($processName in 'language_server','language_server_windows_x64','language_server_windows_arm64') {
    $script:DesktopProcesses = @([pscustomobject]@{ ProcessName = $processName; Id = 501 })
    $desktop = Get-ClientProxyStatus
    Assert-Check ($desktop.Running -and $desktop.OnListen -eq 1) "$processName must count only its own configured loopback connection"
    Assert-Check ($desktop.OnUpstream -eq 1) "$processName must ignore unrelated remote hosts sharing the upstream port"
}
$Once = $true
$script:Screen = ''
$beforeRequests = $script:Requests
Render-MonitorDashboard
Assert-Check ($script:Screen -match '在线\(PID 101\)' -and $script:Screen -match 'broadband-dedup') 'Dashboard must show verified owner PID and effective mode'
Assert-Check ($script:Screen -match '混合\(22001:1/10808:1\)') 'Once must report verified desktop connections'
Invoke-RelayHealthProbe
$null = Invoke-OpenWebDashboardHotkey
Set-MonitorMode 'auto'
Invoke-LaunchTargetHotkey
Assert-Check ($script:Requests -eq $beforeRequests + 1 -and $script:Posts -eq 0 -and $script:Launches -eq 0) 'Once may only fetch local stats; no relay checks, mode changes, browsers or processes'
$script:DesktopProcesses = @()
$Once = $false
$script:ExitCode = 0
Invoke-LaunchTargetHotkey
Assert-Check ($script:LastLaunch.Contains('--client-dir "C:\Sample Data\TokZip"') -and $script:LastLaunch.Contains('--proxy "http://127.0.0.2:22001"')) 'Default launch must pass directory and full proxy address'
Assert-Check ($script:RecentEvents[-1] -notmatch '\[ERR\]|\[WARN\]') 'Zero exit code should confirm the launch request'
Assert-Check ($script:LastLaunch.Contains('--fallback-proxy=')) 'A launch may not silently fall back to an unrelated proxy'
Assert-Check ($script:LastLaunch.Contains('--no-start') -and -not $script:LastLaunch.Contains('--exec')) 'Default Antigravity launch must use dedicated flags and not start a second client'
$TargetExe = 'C:\Client Tools\example.exe'
$script:DesktopProcesses = @(
    [pscustomobject]@{ ProcessName = 'language_server_windows_x64'; Id = 501 }
    [pscustomobject]@{ ProcessName = 'example'; Id = 502; Path = 'C:\Other\example.exe' }
    [pscustomobject]@{ ProcessName = 'example'; Id = 503; Path = $TargetExe }
)
$desktop = Get-ClientProxyStatus
Assert-Check ($desktop.Running -and $desktop.OnListen -eq 0 -and $desktop.OnUpstream -eq 0) 'Explicit targets must exclude language servers and matching basenames in other directories'
$script:Connections += [pscustomobject]@{ OwningProcess = 503; RemoteAddress = '127.0.0.2'; RemotePort = 22001 }
Assert-Check ((Get-ClientProxyStatus).OnListen -eq 1) 'Explicit targets must track the exact executable path'
$MonitorOnly = $true
$beforeLookups = $script:DesktopLookups
$beforeLaunches = $script:Launches
$script:Screen = ''
$Once = $true
Render-MonitorDashboard
$Once = $false
Invoke-LaunchTargetHotkey
Assert-Check ($script:DesktopLookups -eq $beforeLookups -and $script:Launches -eq $beforeLaunches) 'MonitorOnly must skip desktop tracking and disable A'
Assert-Check ($script:Screen -notmatch '\[A\]|按A启' -and $script:Screen -match '仅监控') 'MonitorOnly display must omit desktop launch controls'
$MonitorOnly = $false
$script:DesktopProcesses = @()
$script:LauncherAbsent = $true
Assert-Check ((Get-ClientProxyStatus).ShortText -notmatch '按A启') 'No launch prompt without the optional GUI launcher'
$script:LauncherAbsent = $false
$script:ExitCode = 3
Invoke-LaunchTargetHotkey
Assert-Check ($script:LastLaunch.Contains('--exec "C:\Client Tools\example.exe"') -and $script:LastLaunch.Contains('--client-dir') -and $script:LastLaunch.Contains('--proxy')) 'Custom launch must preserve all arguments'
Assert-Check ($script:LastLaunch.Contains('--no-start') -and $script:LastLaunch.Contains('--fallback-proxy=')) 'Custom launch must also prohibit cold start and fallback'
Assert-Check ($script:RecentEvents[-1] -match '\[ERR\]') 'Launcher rejection must not report success'
$script:Timeout = $true
Invoke-LaunchTargetHotkey
Assert-Check ($script:RecentEvents[-1] -match '\[WARN\]') 'An unconfirmed launcher must not report success'
Set-MonitorMode 'auto'
Assert-Check ($script:Posts -eq 1 -and $script:RecentEvents[-1].Contains('broadband-dedup')) 'Mode confirmation must display actual stats effective_mode'
$script:Listeners[1].OwningProcess = 103
Set-MonitorMode 'bypass'
Invoke-LaunchTargetHotkey
Assert-Check ($script:Posts -eq 1 -and $script:Launches -eq 3) 'Stale snapshots must not authorize mode changes or launch'
$script:Listeners[1].OwningProcess = 101
$script:StatsUnavailable = $true
Set-MonitorMode 'auto'
Assert-Check ($script:Posts -eq 1 -and -not $script:LastStats -and $script:ReqHistory.Count -eq 0) 'Unavailable stats must not reuse a stale snapshot'
$script:StatsUnavailable = $false
$script:ReadyListeners = $script:Listeners
$legacyExe = "$DataDir\agy-wan-client.exe"
$legacy = [pscustomobject]@{ ProcessId = 101; Name = 'agy-wan-client.exe'; ExecutablePath = $legacyExe; CommandLine = ('"{0}" -config "{1}"' -f $legacyExe,$ClientCfg) }
$script:Clients = @($legacy)
Assert-Check ((Get-TokZipClientState).Status -eq 'Blocked') 'Legacy AGY must require explicit opt-in even in the correct directory'
$LegacyAgy = $true
$legacy.ExecutablePath = 'C:\Other\agy-wan-client.exe'
Assert-Check ((Get-TokZipClientState).Status -eq 'Blocked') 'Legacy opt-in cannot cross profile directories'
$legacy.ExecutablePath = $legacyExe
$legacy.CommandLine = 'agy-wan-client.exe -config C:\Other\config.json'
Assert-Check ((Get-TokZipClientState).Status -eq 'Blocked') 'Legacy opt-in must require the matching configuration'
$legacy.CommandLine = ('"{0}" -config "{1}"' -f $legacyExe,$ClientCfg)
$null = Get-MonitorStats
Assert-Check (Test-TokZipControl) 'Explicitly selected legacy AGY should allow manual operations'
$Once = $true
$OpenDashboard = $true
$script:Screen = ''
$beforeRequests = $script:Requests
Render-MonitorDashboard
Assert-Check ($script:Screen -match '旧版兼容') 'Selected AGY must be labeled on screen'
Assert-Check (-not (Open-MonitorDashboard) -and $script:Requests -eq $beforeRequests + 1 -and -not $script:OpenedUrl) 'Once must override OpenDashboard and avoid browser launch'
$Once = $false
Assert-Check ((Open-MonitorDashboard) -and $script:OpenedUrl -eq 'http://127.0.0.1:22002/') 'Dashboard entry must open only the verified profile URL'
$script:OpenedUrl = ''
$script:Listeners = @()
$script:Clients = @($otherClient)
$NoAutoStart = $true
Assert-Check (-not (Open-MonitorDashboard) -and -not $script:OpenedUrl) 'Dashboard entry must honor NoAutoStart when offline'
$NoAutoStart = $false
$script:AllowColdStart = $true
Assert-Check (Open-MonitorDashboard) 'Dashboard entry should cold start a selected idle profile'
Assert-Check ($script:ColdStart -eq '"C:\Sample Data\TokZip\tokzip-client.exe" -config "C:\Sample Data\TokZip\config.json" -data-dir "C:\Sample Data\TokZip"') 'Legacy compatibility cold start must launch only TokZip with isolated configuration and runtime directory'
$script:Listeners = @()
$script:Clients = @($otherClient)
$script:UseFallback = $true
Assert-Check (Ensure-TokZipClientOnline) 'Fallback cold start must verify the spawned PID'
Assert-Check ($script:LastLaunch.Contains('-config "C:\Sample Data\TokZip\config.json" -data-dir "C:\Sample Data\TokZip"')) 'Fallback startup must preserve both config and data-dir'
$script:Clients[1].CommandLine = ('"{0}" --config="{1}" --data-dir=C:\Other' -f $ClientExe,$ClientCfg)
Assert-Check ((Get-TokZipClientState).Status -ne 'Ready') 'A matching config but conflicting data directory must not allow control'
$script:Clients[1].CommandLine = ('"{0}" --config="{1}" --data-dir="{2}"' -f $ClientExe,$ClientCfg,$DataDir)
Assert-Check ((Get-TokZipClientState).Status -eq 'Ready') 'Joined launcher arguments should be recognized'
$script:Clients[1].CommandLine = ('"{0}" -data-dir "{1}"' -f $ClientExe,$DataDir)
Assert-Check ((Get-TokZipClientState).Status -eq 'Ready') 'A data-dir-only client uses config.json in that directory'
$script:DashboardUnavailable = $true
$script:OpenedUrl = ''
Assert-Check (-not (Open-MonitorDashboard) -and -not $script:OpenedUrl) 'Dashboard HEAD failure must not launch a browser or report success'
$script:DashboardUnavailable = $false
$script:Clients = @()
$script:Listeners = @()
$script:UseFallback = $false
Test-StartupTimeout 'tokzip-client.log'
$DefaultDataDir = $DataDir
Test-StartupTimeout 'client.log'
Assert-Check (Ensure-TokZipClientOnline) 'Standard profile can start using the original arguments'
Assert-Check ($script:ColdStart -eq '"C:\Sample Data\TokZip\tokzip-client.exe" -config "C:\Sample Data\TokZip\config.json"') 'Default directory must preserve legacy client startup compatibility'
$script:Clients[0].CommandLine = '  '
Assert-Check ((Get-TokZipClientState).Status -ne 'Ready') 'Whitespace process metadata must not grant control'
$script:AllowColdStart = $false
$OpenDashboard = $false
$LegacyAgy = $false
$script:ConfigJson = '{"listen_addr":"[::1]:22001","admin_addr":"[::1]:22002"}'
Load-ConfigPorts
Assert-Check ($script:ProxyUrl -eq 'http://[::1]:22001' -and $AdminUrl -eq 'http://[::1]:22002') 'IPv6 loopback and ports must be preserved'
$script:RequestedAdminUrl = 'http://192.0.2.10:22002'
Load-ConfigPorts
Assert-Check ((Get-TokZipClientState).Status -eq 'Blocked') 'Remote admin addresses cannot authorize local actions'
$script:RequestedAdminUrl = ''
$script:ConfigJson = '{'
Load-ConfigPorts
Assert-Check ((Get-TokZipClientState).Status -eq 'Blocked') 'Malformed config must fail closed'
Assert-Check ($tree.Extent.Text -notmatch 'Stop-Process|taskkill|\.Kill\(') 'Exiting monitor must not terminate processes'
Assert-Check ($tree.Extent.Text -notmatch 'relay_psk|curl\.exe|\[System.IO.File\]::(Replace|Move)') 'Monitor must not inspect credentials, invoke external probes, or replace binaries'
Write-Output "PASS: $script:Checks offline monitor checks"
