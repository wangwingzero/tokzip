#Requires -Version 5.1
$ErrorActionPreference = 'Stop'
$watchdog = Join-Path $PSScriptRoot 'hub-watchdog.ps1'
if (-not (Test-Path -LiteralPath $watchdog)) {
    $watchdog = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '..\..\tokzip-hub-watchdog.ps1'))
}

function Assert-Check {
    param([bool]$Condition, [string]$Description)
    if (-not $Condition) { throw $Description }
    $script:Checks++
}

$script:Checks = 0
$tmp = Join-Path ([IO.Path]::GetTempPath()) ('tokzip-wd-test-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $tmp -Force | Out-Null
. $watchdog -HubDir $tmp -Port 65501 -AdminPort 0 -NoStart
$script:MonitorPorts = @()
$logFile = Join-Path $tmp 'watchdog-test.log'
try {
    $manifest = Join-Path $tmp 'hub.json'
    Set-Content -LiteralPath $manifest -Value '{"admin_addr":"127.0.0.1:19849","profiles":[]}' -Encoding UTF8
    Assert-Check ((Get-ManifestAdminPort -ManifestPath $manifest -FallbackPort 10849) -eq 19849) 'Manifest admin_addr port must be parsed'
    Assert-Check ((Get-ManifestAdminPort -ManifestPath (Join-Path $tmp 'missing.json') -FallbackPort 10849) -eq 10849) 'Missing manifest must fall back to AdminPort'
    Assert-Check ((Get-ManifestAdminPort -ManifestPath $manifest -FallbackPort 0) -eq 0) 'Zero AdminPort must disable admin check'

    $mpDir = Join-Path $tmp 'mp-profile'
    New-Item -ItemType Directory -Path $mpDir -Force | Out-Null
    Set-Content -LiteralPath (Join-Path $mpDir 'config.json') -Value '{"listen_addr":"127.0.0.1:19828"}' -Encoding UTF8
    $mpManifest = Join-Path $tmp 'mp-hub.json'
    Set-Content -LiteralPath $mpManifest -Value '{"admin_addr":"127.0.0.1:19849","profiles":[{"name":"TestApp","data_dir":"mp-profile"}]}' -Encoding UTF8
    $mpPorts = @(Get-ManifestMonitorPorts -ManifestPath $mpManifest -FallbackPort 19838 -FallbackAdminPort 19849)
    Assert-Check (($mpPorts -join ',') -eq '19828,19838,19849') 'Get-ManifestMonitorPorts must include profile, primary, and admin ports'
    $script:MonitorPorts = @()

    # 2. Port probing (open vs closed)
    $listener = [System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Loopback, 0)
    $listener.Start()
    $openPort = ([System.Net.IPEndPoint]$listener.LocalEndpoint).Port
    try {
        Assert-Check (Test-HubPort -TargetPort $openPort -TimeoutMs 1000) 'Open loopback port must probe true'
    } finally {
        $listener.Stop()
    }
    Assert-Check (-not (Test-HubPort -TargetPort $openPort -TimeoutMs 500)) 'Closed loopback port must probe false'

    # 3. Healthy check requires both primary and admin ports
    $l1 = [System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Loopback, 0)
    $l2 = [System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Loopback, 0)
    $l1.Start(); $l2.Start()
    try {
        $p1 = ([System.Net.IPEndPoint]$l1.LocalEndpoint).Port
        $p2 = ([System.Net.IPEndPoint]$l2.LocalEndpoint).Port
        $script:ManifestAdminPort = $p2
        $Port = $p1
        Assert-Check (Test-HubHealthy) 'Both primary and admin ports listening must be healthy'
        $script:ManifestAdminPort = 0
        $Port = $p1
        Assert-Check (Test-HubHealthy) 'AdminPort=0 skips admin port check'
        $script:ManifestAdminPort = $openPort
        $Port = $p1
        Assert-Check (-not (Test-HubHealthy)) 'Missing admin port must not be healthy'
    } finally {
        $l1.Stop(); $l2.Stop()
    }

    # 4. Process enumeration matches both standard and warmfix names, ignores others
    function Get-CimInstance {
        param($Filter, $ErrorAction)
        if ($script:SimulateCimError) { throw 'CIM unavailable' }
        return $script:SimProcesses
    }
    $hubDir = Join-Path $tmp 'hub'
    $manifestPath = Join-Path $hubDir 'hub.json'
    $script:SimProcesses = @(
        [pscustomobject]@{ ProcessId = 11; Name = 'tokzip-client.exe'; ExecutablePath = (Join-Path $hubDir 'tokzip-client.exe'); CommandLine = ('"{0}" -hub "{1}"' -f (Join-Path $hubDir 'tokzip-client.exe'), $manifestPath) }
        [pscustomobject]@{ ProcessId = 12; Name = 'tokzip-client-warmfix.exe'; ExecutablePath = (Join-Path $hubDir 'tokzip-client-warmfix.exe'); CommandLine = ('"{0}" -hub {1}' -f (Join-Path $hubDir 'tokzip-client-warmfix.exe'), $manifestPath) }
        [pscustomobject]@{ ProcessId = 13; Name = 'tokzip-client.exe'; ExecutablePath = (Join-Path $hubDir 'tokzip-client.exe'); CommandLine = ('"{0}" -config "{1}"' -f (Join-Path $hubDir 'tokzip-client.exe'), (Join-Path $hubDir 'config.json')) }
        [pscustomobject]@{ ProcessId = 14; Name = 'tokzip-client-warmfix.exe'; ExecutablePath = 'C:\Other\tokzip-client-warmfix.exe'; CommandLine = ('"{0}" -hub "{1}"' -f 'C:\Other\tokzip-client-warmfix.exe', $manifestPath) }
        [pscustomobject]@{ ProcessId = 15; Name = 'tokzip-client.exe'; ExecutablePath = (Join-Path $hubDir 'tokzip-client.exe'); CommandLine = ('"{0}" --hub={1}' -f (Join-Path $hubDir 'tokzip-client.exe'), $manifestPath) }
    )
    $script:SimulateCimError = $false
    $managed = Get-ManagedHubProcesses -TargetHubDir $hubDir -ManifestPath $manifestPath
    Assert-Check ($managed -is [array]) 'Managed process query must return an array'
    Assert-Check ($managed.Count -eq 3) 'Must match standard, warmfix, and --hub= variants in HubDir only'
    Assert-Check (($managed.ProcessId -contains 11) -and ($managed.ProcessId -contains 12) -and ($managed.ProcessId -contains 15)) 'Matched PIDs must include both executable names'
    Assert-Check (-not ($managed.ProcessId -contains 13)) 'Non-hub -config process must not match'
    Assert-Check (-not ($managed.ProcessId -contains 14)) 'Process outside HubDir must not match'
    $script:SimulateCimError = $true
    $managed = Get-ManagedHubProcesses -TargetHubDir $hubDir -ManifestPath $manifestPath
    Assert-Check ($null -eq $managed) 'CIM failure must return null (fail-safe), not empty array'
    $script:SimulateCimError = $false

    # 5. Empty result still behaves as array with Count=0
    $script:SimProcesses = @()
    $managed = Get-ManagedHubProcesses -TargetHubDir $hubDir -ManifestPath $manifestPath
    Assert-Check (($null -ne $managed) -and ($managed.Count -eq 0)) 'No matching process must return empty array'

    # 6. Stop-ManagedProcess refuses non-Hub process names
    function Get-Process {
        param([int]$Id, [switch]$ErrorAction)
        if ($Id -eq 999) { return [pscustomobject]@{ Id = 999; ProcessName = 'explorer' } }
        return $null
    }
    $script:StopCalled = $false
    function Stop-Process {
        param([int]$Id, [switch]$Force, $ErrorAction)
        $script:StopCalled = $true
    }
    Assert-Check (-not (Stop-ManagedProcess -TargetPid 999)) 'Must refuse to stop non-Hub process'
    Assert-Check (-not $script:StopCalled) 'Stop-Process must not be invoked for non-Hub process'

    # 7. Start-Hub logs actual executable name and waits for readiness
    $fakeExe = Join-Path $hubDir 'tokzip-client-warmfix.exe'
    New-Item -ItemType File -Path $fakeExe -Force | Out-Null
    $logFile = Join-Path $tmp 'watchdog-test.log'
    function Start-Process {
        param($FilePath, $ArgumentList, $WorkingDirectory, $WindowStyle, [switch]$PassThru)
        return [pscustomobject]@{ Id = 4321 }
    }
    # Point ports at the open listener for readiness check
    $l1 = [System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Loopback, 0)
    $l1.Start()
    try {
        $Port = ([System.Net.IPEndPoint]$l1.LocalEndpoint).Port
        $script:ManifestAdminPort = 0
        $null = Start-Hub -ExePath $fakeExe -ManifestPath $manifest -WorkingDir $hubDir -WaitSeconds 2
        $logText = Get-Content -LiteralPath $logFile -Raw -Encoding UTF8
        Assert-Check ($logText -match '\[START\] launched tokzip-client-warmfix\.exe -hub hub\.json \(PID 4321\)') 'Start-Hub log must report actual exe name'
        Assert-Check ($logText -match '\[OK\] 127\.0\.0\.1:') 'Start-Hub must log OK once port is ready'
    } finally {
        $l1.Stop()
    }

    # 8. -Once -NoStart on a healthy port must not launch and logs OK
    $l1 = [System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Loopback, 0)
    $l1.Start()
    try {
        $Port = ([System.Net.IPEndPoint]$l1.LocalEndpoint).Port
        $script:ManifestAdminPort = 0
        $beforeLog = if (Test-Path -LiteralPath $logFile) { (Get-Content -LiteralPath $logFile -Raw -Encoding UTF8).Length } else { 0 }
        $script:Launches = 0
        function Start-Process { $script:Launches++; return [pscustomobject]@{ Id = 1 } }
        & $watchdog -Once -NoStart -HubDir $tmp -Port $Port -AdminPort 0 -ConnectTimeoutMs 500
        Assert-Check ($script:Launches -eq 0) '-Once -NoStart must not launch Hub'
        $logText = Get-Content -LiteralPath (Join-Path $tmp 'hub-watchdog.log') -Raw -Encoding UTF8
        Assert-Check ($logText -match '\[OK\] 127\.0\.0\.1:') '-Once on healthy port must log OK'
    } finally {
        $l1.Stop()
    }

    Write-Output "PASS: $script:Checks offline watchdog checks"
} finally {
    Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
}
