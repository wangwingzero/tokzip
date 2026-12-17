#Requires -Version 5.1
[CmdletBinding()]
param(
    [int]$TickSeconds = 5,
    [switch]$Once,
    [switch]$NoAutoStart,
    [switch]$LegacyAgy,
    [switch]$OpenDashboard,
    [switch]$MonitorOnly,
    [string]$TargetExe = '',
    [string]$DataDir = '',
    [string]$AdminUrl = ''
)

$ErrorActionPreference = 'Stop'

if (-not $Once -and -not $OpenDashboard) {
    try {
        $null = cmd /c 'chcp 65001 >nul'
        $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
        [Console]::InputEncoding  = $utf8NoBom
        [Console]::OutputEncoding = $utf8NoBom
        $OutputEncoding           = $utf8NoBom
    } catch {}
}

$ESC = [string][char]27

$DefaultDataDir = Join-Path $env:LOCALAPPDATA 'tokzip'
if (-not $DataDir) { $DataDir = $DefaultDataDir }
$DataDir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($DataDir)
if ($DataDir.Length -gt 3) { $DataDir = $DataDir.TrimEnd('\') }
if ($TargetExe) { $TargetExe = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($TargetExe) }
$script:RequestedAdminUrl = $AdminUrl
$AdminUrl = 'http://127.0.0.1:10829'

$ClientExe    = Join-Path $DataDir 'tokzip-client.exe'
$ClientCfg    = Join-Path $DataDir 'config.json'
$LaunchExe    = Join-Path $DataDir 'tokzip-launch.exe'

$script:ListenPort            = 10828
$script:UpstreamPort          = 10808
$script:UpstreamIsDirect      = $false
$script:RecentEvents          = New-Object System.Collections.Generic.List[string]
$script:LastVpsChecks         = @()
$script:LastVpsTime           = ''
$script:ReqHistory            = New-Object System.Collections.Generic.List[object]
$script:SeenReqKeys           = @{}
$script:ViewMode              = 'summary'
$script:FilterMode            = 'inference'
$script:Paused                = $false
$script:DetailScrollOffset    = 0
$script:LastPageRows          = 10
$script:LastStats             = $null
$script:LastFrameText         = ''
$script:LastWinWidth          = 0
$script:LastWinHeight         = 0
$script:LastRenderedLines     = 0
$script:UseVT                 = $false
$script:LastClientUptime      = -1
$script:LastClientStartedAt   = ''
$script:LastClientId          = 0

$script:AnsiColorMap = @{
    'Black'       = "$ESC[30m"
    'DarkRed'     = "$ESC[31m"
    'DarkGreen'   = "$ESC[32m"
    'DarkYellow'  = "$ESC[33m"
    'DarkBlue'    = "$ESC[34m"
    'DarkMagenta' = "$ESC[35m"
    'DarkCyan'    = "$ESC[36m"
    'Gray'        = "$ESC[37m"
    'DarkGray'    = "$ESC[90m"
    'Red'         = "$ESC[91m"
    'Green'       = "$ESC[92m"
    'Yellow'      = "$ESC[93m"
    'Blue'        = "$ESC[94m"
    'Magenta'     = "$ESC[95m"
    'Cyan'        = "$ESC[96m"
    'White'       = "$ESC[97m"
}

function Add-MonitorEvent {
    param(
        [string]$Message,
        [string]$Level = 'INFO'
    )
    $ts = Get-Date -Format 'HH:mm:ss'
    $script:RecentEvents.Add("[$ts][$Level] $Message")
    while ($script:RecentEvents.Count -gt 6) {
        $script:RecentEvents.RemoveAt(0)
    }
}

function Get-PropValue {
    param(
        [object]$Obj,
        [string]$Name,
        [object]$Default = $null
    )
    if ($null -eq $Obj) { return $Default }
    $prop = $Obj.PSObject.Properties[$Name]
    if ($null -eq $prop -or $null -eq $prop.Value) { return $Default }
    return $prop.Value
}

function Get-LocalEndpoint {
    param([string]$Address)
    if ($Address -notmatch '^(?:http://)?(\[[^\]]+\]|[^:/?#@\s]+):(\d{1,5})/?$') { throw 'Invalid endpoint' }
    $hostText = $Matches[1].Trim([char[]]'[]')
    $port = [int]$Matches[2]
    if ($hostText -eq 'localhost') { $hostText = '127.0.0.1' }
    $addressValue = [Net.IPAddress]::Parse($hostText)
    if (-not [Net.IPAddress]::IsLoopback($addressValue) -or $port -lt 1 -or $port -gt 65535) { throw 'Invalid local endpoint' }
    $hostPart = if ($addressValue.AddressFamily -eq 'InterNetworkV6') { "[$addressValue]" } else { "$addressValue" }
    return [pscustomobject]@{ Address = $addressValue.ToString(); Port = $port; Url = "http://${hostPart}:$port" }
}

function Load-ConfigPorts {
    $script:EndpointsValid = $false
    $script:ConfigMatches = $false
    try {
        $cfg = $null
        if (Test-Path -LiteralPath $ClientCfg) {
            $cfg = Get-Content -LiteralPath $ClientCfg -Raw -Encoding UTF8 | ConvertFrom-Json
        }
        $listenAddr = [string](Get-PropValue $cfg 'listen_addr' '')
        $adminAddr = [string](Get-PropValue $cfg 'admin_addr' '')
        if (-not $listenAddr) { $listenAddr = '127.0.0.1:10828' }
        if (-not $adminAddr) { $adminAddr = '127.0.0.1:10829' }
        $listen = Get-LocalEndpoint $listenAddr
        $configuredAdmin = Get-LocalEndpoint $adminAddr
        $admin = if ($script:RequestedAdminUrl) { Get-LocalEndpoint $script:RequestedAdminUrl } else { $configuredAdmin }
        if ($listen.Port -eq $admin.Port) { throw 'Overlapping endpoints' }
        $script:ListenPort = $listen.Port
        $script:ListenAddress = $listen.Address
        $script:ProxyUrl = $listen.Url
        $script:AdminPort = $admin.Port
        $script:AdminAddress = $admin.Address
        $script:AdminUrl = $admin.Url
        $uAddr = ([string](Get-PropValue $cfg 'upstream_socks5' '')).Trim()
        $dirFlag = [bool](Get-PropValue $cfg 'direct_relay' $false)
        $script:UpstreamAddress = '127.0.0.1'
        $script:UpstreamPort = 10808
        $script:UpstreamIsDirect = $false
        if ($uAddr -match '^(?i)direct$' -or ($uAddr -eq '' -and $dirFlag)) {
            $script:UpstreamIsDirect = $true
            $script:UpstreamPort = 0
        } elseif ($uAddr -match ':(\d+)$') {
            $script:UpstreamPort = [int]$Matches[1]
            try { $script:UpstreamAddress = (Get-LocalEndpoint $uAddr).Address } catch { $script:UpstreamAddress = '' }
        }
        $script:ConfigMatches = $cfg -is [pscustomobject] -and $admin.Url -eq $configuredAdmin.Url
        $script:EndpointsValid = $true
    } catch {
        Add-MonitorEvent '未能确认配置或本机监听地址，已禁止自动启动及控制' 'WARN'
    }
}

function Enable-ConsoleVirtualTerminal {
    if ($Once -or [Console]::IsOutputRedirected) { return $false }
    try {
        if (-not ('TokZipWin32Console' -as [type])) {
            Add-Type -TypeDefinition @"
using System;
using System.Runtime.InteropServices;
public static class TokZipWin32Console {
    [DllImport("kernel32.dll", SetLastError = true)]
    public static extern IntPtr GetStdHandle(int nStdHandle);

    [DllImport("kernel32.dll", SetLastError = true)]
    public static extern bool GetConsoleMode(IntPtr hConsoleHandle, out uint lpMode);

    [DllImport("kernel32.dll", SetLastError = true)]
    public static extern bool SetConsoleMode(IntPtr hConsoleHandle, uint dwMode);
}
"@ -ErrorAction Stop
        }
        $handle = [TokZipWin32Console]::GetStdHandle(-11)
        if ($handle -eq [IntPtr]::Zero -or $handle -eq [IntPtr]::new(-1)) {
            return $false
        }
        [uint32]$mode = 0
        if (-not [TokZipWin32Console]::GetConsoleMode($handle, [ref]$mode)) {
            return $false
        }
        $newMode = $mode -bor [uint32]0x0004
        if ($newMode -ne $mode) {
            if (-not [TokZipWin32Console]::SetConsoleMode($handle, $newMode)) {
                return $false
            }
        }
        return $true
    } catch {
        return $false
    }
}

function Get-ConsoleSize {
    $w = 95
    $h = 27
    if (-not [Console]::IsOutputRedirected) {
        try {
            $cw = [Console]::WindowWidth
            if ($cw -ge 40) { $w = $cw }
        } catch {}
        try {
            $ch = [Console]::WindowHeight
            if ($ch -ge 10) { $h = $ch }
        } catch {}
    }
    return [pscustomobject]@{
        Width  = $w
        Height = $h
    }
}

function Get-CharDisplayWidth {
    param([char]$Ch)
    $code = [int]$Ch
    if (($code -ge 0x1100 -and $code -le 0x115F) -or
        ($code -ge 0x2E80 -and $code -le 0xA4CF) -or
        ($code -ge 0xAC00 -and $code -le 0xD7AF) -or
        ($code -ge 0xF900 -and $code -le 0xFAFF) -or
        ($code -ge 0xFE10 -and $code -le 0xFE6F) -or
        ($code -ge 0xFF00 -and $code -le 0xFF60) -or
        ($code -ge 0xFFE0 -and $code -le 0xFFE6)) {
        return 2
    }
    return 1
}

function Sanitize-ConsoleText {
    param([string]$Text)
    if ($null -eq $Text) { return '' }
    $s = ([string]$Text) -replace '[\r\n\t]+', ' '
    return ($s -replace '[\x00-\x1F\x7F]', '')
}

function Get-ConsoleDisplayWidth {
    param([string]$Text)
    $clean = Sanitize-ConsoleText -Text $Text
    $cols = 0
    foreach ($ch in $clean.ToCharArray()) {
        $cols += (Get-CharDisplayWidth -Ch $ch)
    }
    return $cols
}

function Format-ConsoleLineWidth {
    param(
        [string]$Text,
        [int]$MaxCols,
        [switch]$Pad
    )
    $clean = Sanitize-ConsoleText -Text $Text
    if ($MaxCols -le 0) { return '' }
    if ($MaxCols -le 4) {
        $sbSmall = New-Object System.Text.StringBuilder
        $cSmall = 0
        foreach ($ch in $clean.ToCharArray()) {
            $cw = Get-CharDisplayWidth -Ch $ch
            if (($cSmall + $cw) -gt $MaxCols) { break }
            $null = $sbSmall.Append($ch)
            $cSmall += $cw
        }
        if ($Pad -and $cSmall -lt $MaxCols) {
            $null = $sbSmall.Append((' ' * ($MaxCols - $cSmall)))
        }
        return $sbSmall.ToString()
    }

    $totalCols = Get-ConsoleDisplayWidth -Text $clean
    if ($totalCols -le $MaxCols) {
        if ($Pad -and $totalCols -lt $MaxCols) {
            return ($clean + (' ' * ($MaxCols - $totalCols)))
        }
        return $clean
    }

    $sb = New-Object System.Text.StringBuilder
    $cols = 0
    $limit = $MaxCols - 3
    foreach ($ch in $clean.ToCharArray()) {
        $cw = Get-CharDisplayWidth -Ch $ch
        if (($cols + $cw) -gt $limit) { break }
        $null = $sb.Append($ch)
        $cols += $cw
    }
    $null = $sb.Append('...')
    $cols += 3
    if ($Pad -and $cols -lt $MaxCols) {
        $null = $sb.Append((' ' * ($MaxCols - $cols)))
    }
    return $sb.ToString()
}

function Format-ConsoleSegments {
    param(
        [array]$Segments,
        [int]$MaxCols,
        [switch]$Pad
    )
    $out = New-Object System.Collections.Generic.List[object]
    if ($MaxCols -le 0) { return $out.ToArray() }

    $sanitized = New-Object System.Collections.Generic.List[object]
    $totalCols = 0
    foreach ($seg in $Segments) {
        $txt = Sanitize-ConsoleText -Text ([string]$seg.Text)
        if ($txt.Length -eq 0) { continue }
        $col = if ($seg.Color) { [string]$seg.Color } else { 'Gray' }
        $totalCols += (Get-ConsoleDisplayWidth -Text $txt)
        $sanitized.Add([pscustomobject]@{ Text = $txt; Color = $col })
    }

    if ($totalCols -le $MaxCols) {
        foreach ($s in $sanitized) { $out.Add($s) }
        if ($Pad -and $totalCols -lt $MaxCols) {
            $out.Add([pscustomobject]@{ Text = (' ' * ($MaxCols - $totalCols)); Color = 'Gray' })
        }
        return $out.ToArray()
    }

    $needEllipsis = ($MaxCols -gt 4)
    $limit = if ($needEllipsis) { $MaxCols - 3 } else { $MaxCols }
    $used = 0
    $lastColor = 'Gray'
    foreach ($s in $sanitized) {
        if ($used -ge $limit) { break }
        $sb = New-Object System.Text.StringBuilder
        foreach ($ch in $s.Text.ToCharArray()) {
            $cw = Get-CharDisplayWidth -Ch $ch
            if (($used + $cw) -gt $limit) {
                if ($sb.Length -gt 0) {
                    $out.Add([pscustomobject]@{ Text = $sb.ToString(); Color = $s.Color })
                    $lastColor = $s.Color
                }
                $used = $limit + 1
                break
            }
            $null = $sb.Append($ch)
            $used += $cw
        }
        if ($used -le $limit -and $sb.Length -gt 0) {
            $out.Add([pscustomobject]@{ Text = $sb.ToString(); Color = $s.Color })
            $lastColor = $s.Color
        }
    }

    $actualCols = 0
    foreach ($item in $out) {
        $actualCols += (Get-ConsoleDisplayWidth -Text $item.Text)
    }
    if ($needEllipsis) {
        $out.Add([pscustomobject]@{ Text = '...'; Color = $lastColor })
        $actualCols += 3
    }
    if ($Pad -and $actualCols -lt $MaxCols) {
        $out.Add([pscustomobject]@{ Text = (' ' * ($MaxCols - $actualCols)); Color = 'Gray' })
    }
    return $out.ToArray()
}

function Format-SectionDivider {
    param(
        [string]$Title,
        [int]$TotalCols = 88
    )
    $prefix = "-- $Title "
    $w = Get-ConsoleDisplayWidth -Text $prefix
    $rem = [math]::Max(3, $TotalCols - $w)
    return ($prefix + ('-' * $rem))
}

function New-DisplayLine {
    param(
        [string]$Text,
        [string]$Color = 'Gray'
    )
    return [pscustomobject]@{
        Segments = @(
            [pscustomobject]@{ Text = $Text; Color = $Color }
        )
    }
}

function New-SegmentedLine {
    param([array]$Segments)
    return [pscustomobject]@{
        Segments = $Segments
    }
}

function Pad-DisplayRight {
    param(
        [string]$Text,
        [int]$Cols
    )
    $clean = Sanitize-ConsoleText -Text $Text
    $w = Get-ConsoleDisplayWidth -Text $clean
    if ($w -gt $Cols) {
        return (Format-ConsoleLineWidth -Text $clean -MaxCols $Cols)
    }
    if ($w -lt $Cols) {
        return ($clean + (' ' * ($Cols - $w)))
    }
    return $clean
}

function Pad-DisplayLeft {
    param(
        [string]$Text,
        [int]$Cols
    )
    $clean = Sanitize-ConsoleText -Text $Text
    $w = Get-ConsoleDisplayWidth -Text $clean
    if ($w -gt $Cols) {
        return (Format-ConsoleLineWidth -Text $clean -MaxCols $Cols)
    }
    if ($w -lt $Cols) {
        return ((' ' * ($Cols - $w)) + $clean)
    }
    return $clean
}

function Format-HumanBytes {
    param([double]$Bytes)
    if ($Bytes -lt 0) { $Bytes = 0 }
    if ($Bytes -lt 1024) {
        return ("{0:N0}B" -f $Bytes)
    }
    if ($Bytes -lt 1048576) {
        $kb = $Bytes / 1024.0
        if ([math]::Round($kb, 1) -ge 100) {
            return ("{0:N0}K" -f $kb)
        }
        return ("{0:N1}K" -f $kb)
    }
    $mb = $Bytes / 1048576.0
    if ([math]::Round($mb, 1) -ge 100) {
        return ("{0:N0}M" -f $mb)
    }
    if ([math]::Round($mb, 2) -ge 10) {
        return ("{0:N1}M" -f $mb)
    }
    return ("{0:N2}M" -f $mb)
}

function Format-MsCompact {
    param([int64]$Ms)
    if ($Ms -le 0) { return '-' }
    if ($Ms -lt 1000) { return ("{0}ms" -f $Ms) }
    if ($Ms -lt 60000) { return ("{0:N1}s" -f ($Ms / 1000.0)) }
    return ("{0:N1}m" -f ($Ms / 60000.0))
}

function Format-DurationShort {
    param([double]$Seconds)
    if ($Seconds -le 0) { return '0.0s' }
    if ($Seconds -lt 60) { return ("{0:N1}s" -f $Seconds) }
    $total = [int][math]::Floor($Seconds)
    if ($total -lt 3600) {
        $m = [int][math]::Floor($total / 60)
        $s = $total % 60
        return ("{0}m{1:00}s" -f $m, $s)
    }
    $h = [int][math]::Floor($total / 3600)
    $m2 = [int][math]::Floor(($total % 3600) / 60)
    return ("{0}h{1:00}m" -f $h, $m2)
}

function Format-ShortPath {
    param([string]$Path)
    if (-not $Path) { return '-' }
    $p = $Path.Split('?')[0]
    if ($p -match '(?i)/chat/completions$') { return 'chatComp' }
    if ($p -match '(?i)/responses$') { return 'responses' }
    if ($p -match '(?i)/messages$') { return 'messages' }
    $idx = $p.LastIndexOf(':')
    if ($idx -ge 0 -and $idx -lt ($p.Length - 1)) {
        $p = $p.Substring($idx + 1)
    } else {
        $idx2 = $p.LastIndexOf('/')
        if ($idx2 -ge 0 -and $idx2 -lt ($p.Length - 1)) {
            $p = $p.Substring($idx2 + 1)
        }
    }
    switch -Exact ($p) {
        'streamGenerateContent'    { return 'streamGen' }
        'generateContent'          { return 'genCont' }
        'fetchAvailableModels'     { return 'fetchModels' }
        'cascadeNuxes'             { return 'cascadeNux' }
        'retrieveUserQuotaSummary' { return 'quotaSum' }
        'loadCodeAssist'           { return 'loadCode' }
        'fetchUserInfo'            { return 'userInfo' }
        'fetchAdminControls'       { return 'adminCtrl' }
        'listExperiments'          { return 'listExp' }
        'writeTrajectoryAcls'      { return 'writeAcl' }
        'recordTrajectory'         { return 'recTraj' }
        default { return $p }
    }
}

function Format-ShortVia {
    param([string]$Via)
    if (-not $Via) { return 'relay' }
    if ($Via -like 'relay:*') {
        return $Via.Substring(6)
    }
    switch -Exact ($Via) {
        'direct-small'  { return 'dir-sml' }
        'direct-bypass' { return 'bypass' }
        'fail-open'     { return 'failopen' }
        default         { return $Via }
    }
}

function Test-IsInferenceRecord {
    param([object]$Rec)
    if ($null -eq $Rec) { return $false }
    $path = [string](Get-PropValue $Rec 'path' '')
    $via  = [string](Get-PropValue $Rec 'via' '')
    $rawB = [int64](Get-PropValue $Rec 'raw_bytes' 0)
    $reused = [int](Get-PropValue $Rec 'reused_chunks' 0)
    $status = [int](Get-PropValue $Rec 'status' 0)
    if ($path -match '(?i)generateContent|/chat/completions|/responses|/messages') { return $true }
    if ($via -like 'relay:*') { return $true }
    if ($rawB -ge 4096) { return $true }
    if ($reused -gt 0) { return $true }
    if ($status -ge 400 -or $status -le 0) { return $true }
    return $false
}

function Get-ReqDedupKey {
    param([object]$Rec)
    $t = [string](Get-PropValue $Rec 'time' '')
    $p = [string](Get-PropValue $Rec 'path' '')
    $rawB = [string](Get-PropValue $Rec 'raw_bytes' 0)
    $wireB = [string](Get-PropValue $Rec 'wire_bytes' 0)
    $elMs = [string](Get-PropValue $Rec 'elapsed_ms' 0)
    $via = [string](Get-PropValue $Rec 'via' '')
    return "$t|$p|$rawB|$wireB|$elMs|$via"
}

function Reset-ClientSession {
    $script:ReqHistory.Clear()
    $script:SeenReqKeys.Clear()
    $script:DetailScrollOffset = 0
    $script:LastStats = $null
    $script:LastClientStartedAt = ''
    $script:LastClientUptime = -1
    $script:LastClientId = 0
    $script:LastVpsChecks = @()
    $script:LastVpsTime = ''
}

function Update-RequestHistory {
    param([object]$Stats)
    if ($null -eq $Stats) { return }
    $startedAt = [string](Get-PropValue $Stats 'started_at' '')
    $up = [int64](Get-PropValue $Stats 'uptime_sec' -1)
    $clientId = [int](Get-PropValue $script:ClientState 'Id' 0)
    $hasStartTimes = $startedAt -and $script:LastClientStartedAt
    if (($clientId -and $script:LastClientId -and $clientId -ne $script:LastClientId) -or
        ($hasStartTimes -and $startedAt -cne $script:LastClientStartedAt) -or
        (-not $hasStartTimes -and $up -ge 0 -and $up -lt $script:LastClientUptime)) {
        Reset-ClientSession
    }
    if ($startedAt) { $script:LastClientStartedAt = $startedAt }
    if ($up -ge 0) { $script:LastClientUptime = $up }
    if ($clientId) { $script:LastClientId = $clientId }

    $recent = Get-PropValue $Stats 'recent' $null
    if ($null -eq $recent) { return }
    foreach ($r in @($recent)) {
        if ($null -eq $r) { continue }
        $key = Get-ReqDedupKey -Rec $r
        if (-not $script:SeenReqKeys.ContainsKey($key)) {
            $script:SeenReqKeys[$key] = $true
            $script:ReqHistory.Add($r)
        }
    }
    while ($script:ReqHistory.Count -gt 200) {
        $old = $script:ReqHistory[0]
        $script:ReqHistory.RemoveAt(0)
        $oldKey = Get-ReqDedupKey -Rec $old
        if ($script:SeenReqKeys.ContainsKey($oldKey)) {
            $script:SeenReqKeys.Remove($oldKey)
        }
    }
}

function Format-WarmSummary {
    param([object]$Stats)
    $warmCount = Get-PropValue $Stats 'warm_requests'
    $warmPercent = Get-PropValue $Stats 'warm_saved_percent'
    $hasRawProp = ($null -ne $Stats) -and (@($Stats.PSObject.Properties.Name) -contains 'warm_raw_bytes')
    if ($null -eq $warmCount) {
        $warmCount = 0
        $rawSum = 0.0
        $wireSum = 0.0
        foreach ($record in $script:ReqHistory) {
            if ([int](Get-PropValue $record 'reused_chunks' 0) -gt 0 -and [double](Get-PropValue $record 'raw_bytes' 0) -gt 0) {
                $warmCount++
                $rawSum += [double](Get-PropValue $record 'raw_bytes' 0)
                $wireSum += [double](Get-PropValue $record 'wire_bytes' 0)
            }
        }
    } else {
        $rawSum = [double](Get-PropValue $Stats 'warm_raw_bytes' 0)
        $wireSum = Get-PropValue $Stats 'warm_wire_bytes'
    }
    if ([int64]$warmCount -le 0) { return '--(0)' }
    if ($rawSum -le 0 -and ($null -ne $wireSum -or $hasRawProp)) { return '--(0)' }
    if ($null -eq $warmPercent) {
        if ($rawSum -le 0 -or $null -eq $wireSum) { return "--($warmCount)" }
        $warmPercent = [math]::Max(0.0, ($rawSum - $wireSum) * 100.0 / $rawSum)
    }
    return ("均省{0:N1}%({1})" -f [double]$warmPercent, $warmCount)
}

function Format-ColdSummary {
    $cRawSum = 0.0
    $cWireSum = 0.0
    $cCnt = 0
    foreach ($hr in $script:ReqHistory) {
        $rc = [int](Get-PropValue $hr 'reused_chunks' 0)
        $nc = [int](Get-PropValue $hr 'new_chunks' 0)
        $hrRaw = [double](Get-PropValue $hr 'raw_bytes' 0)
        $hv = [string](Get-PropValue $hr 'via' '')
        if ($rc -eq 0 -and $hrRaw -gt 0 -and ($hv -like 'relay:*' -or $nc -gt 0)) {
            $cCnt++
            $cRawSum += $hrRaw
            $cWireSum += [double](Get-PropValue $hr 'wire_bytes' 0)
        }
    }
    if ($cCnt -gt 0 -and $cRawSum -gt 0) {
        $coldPct = [math]::Max(0.0, ($cRawSum - $cWireSum) * 100.0 / $cRawSum)
        return ("首轮{0:N1}%" -f $coldPct)
    }
    return '首轮--'
}

function Invoke-DetachedProcess {
    param(
        [Parameter(Mandatory = $true)][string]$CommandLine,
        [Parameter(Mandatory = $true)][string]$WorkingDirectory
    )
    try {
        $res = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{
            CommandLine      = $CommandLine
            CurrentDirectory = $WorkingDirectory
        }
        if ($res -and [int]$res.ReturnValue -eq 0) {
            return [int]$res.ProcessId
        }
    } catch {}
    return 0
}

function Get-MonitorMutexName {
    param([string]$Directory)
    $profilePath = [IO.Path]::GetFullPath($Directory).TrimEnd('\').ToUpperInvariant()
    $digest = [Security.Cryptography.SHA256]::Create()
    try {
        $hash = $digest.ComputeHash([Text.Encoding]::UTF8.GetBytes($profilePath))
        return 'Local\TokZipMonitorLock-' + [BitConverter]::ToString($hash).Replace('-', '')
    } finally {
        $digest.Dispose()
    }
}

function Get-ClientPathArgument {
    param([string]$CommandLine, [string]$Name, [string]$Fallback)
    $flags = [regex]::Matches($CommandLine, '(?:^|\s)"?--?' + $Name + '(?=\s|=|"|$)')
    if ($flags.Count -eq 0) { return $Fallback }
    $values = [regex]::Matches($CommandLine, '(?:^|\s)--?' + $Name + '(?:=|\s+)(?:"([^"]+)"|([^\s"]+))(?=\s|$)')
    if ($flags.Count -ne 1 -or $values.Count -ne 1) { throw 'Ambiguous argument' }
    $path = $values[0].Groups[1].Value + $values[0].Groups[2].Value
    if ($path -notmatch '^[A-Za-z]:[\\/]') { throw 'Relative path' }
    $fullPath = [IO.Path]::GetFullPath($path)
    if ($fullPath.Length -gt 3) { $fullPath = $fullPath.TrimEnd('\') }
    return $fullPath
}

function Get-ClientProfile {
    param([object]$Client)
    if ([string]::IsNullOrWhiteSpace($Client.CommandLine) -or $Client.CommandLine -match '(?:^|\s)"?--"?(?:\s|$)' -or
        $Client.ExecutablePath -notmatch '^[A-Za-z]:[\\/]' -or
        [IO.Path]::GetFileName($Client.ExecutablePath) -ne $Client.Name) { return $null }
    $exeDir = [IO.Path]::GetDirectoryName([IO.Path]::GetFullPath($Client.ExecutablePath))
    switch ($Client.Name) {
        'tokzip-client.exe' { $defaultDir = $DefaultDataDir }
        'agy-wan-client.exe' { $defaultDir = Join-Path $env:LOCALAPPDATA 'agy-wan-accel' }
        default { return $null }
    }
    $runtimeDir = Get-ClientPathArgument $Client.CommandLine 'data-dir' ''
    $defaultConfig = if ($runtimeDir -and $Client.Name -eq 'tokzip-client.exe') {
        Join-Path $runtimeDir 'config.json'
    } elseif ($exeDir -eq $defaultDir) {
        Join-Path $defaultDir 'config.json'
    } else { '' }
    $config = Get-ClientPathArgument $Client.CommandLine 'config' $defaultConfig
    if (-not $config) { return $null }
    return [pscustomobject]@{ ExeDir = $exeDir; Config = $config; RuntimeDir = $runtimeDir }
}

function Get-TokZipClientState {
    $state = [pscustomobject]@{ Status = 'Blocked'; Id = 0; Legacy = $false; Reason = '无法确认本机配置或端口归属' }
    if (-not $script:EndpointsValid) { return $state }
    try {
        $listeners = @(Get-NetTCPConnection -State Listen -ErrorAction Stop | Where-Object {
            $_.LocalPort -in $script:ListenPort,$script:AdminPort
        })
        $clients = @(Get-CimInstance -ClassName Win32_Process -Filter "Name='tokzip-client.exe' OR Name='agy-wan-client.exe'" -ErrorAction Stop)
        if ($listeners.Count -eq 0) {
            foreach ($client in $clients) {
                $profileInfo = Get-ClientProfile $client
                if (-not $profileInfo -or $profileInfo.ExeDir -eq $DataDir -or $profileInfo.RuntimeDir -eq $DataDir -or
                    $profileInfo.Config -eq $ClientCfg -or [IO.Path]::GetDirectoryName($profileInfo.Config) -eq $DataDir) {
                    $state.Reason = '已有客户端进程，未确认所选实例空闲，请手动核实'
                    return $state
                }
            }
            if ($script:ConfigMatches) {
                $state.Status = 'Idle'
                $state.Reason = '所选端口尚未监听'
            }
            return $state
        }
        $state.Reason = '双端口占用或归属冲突，请手动核实'
        $proxy = @($listeners | Where-Object { $_.LocalPort -eq $script:ListenPort -and $_.LocalAddress -eq $script:ListenAddress })
        $admin = @($listeners | Where-Object { $_.LocalPort -eq $script:AdminPort -and $_.LocalAddress -eq $script:AdminAddress })
        if ($listeners.Count -ne 2 -or $proxy.Count -ne 1 -or $admin.Count -ne 1 -or
            $proxy[0].OwningProcess -ne $admin[0].OwningProcess) { return $state }
        $owners = @($clients | Where-Object { $_.ProcessId -eq $admin[0].OwningProcess })
        if ($owners.Count -ne 1) { return $state }
        $owner = $owners[0]
        $isLegacy = $LegacyAgy -and $owner.Name -eq 'agy-wan-client.exe' -and $owner.ExecutablePath -eq (Join-Path $DataDir 'agy-wan-client.exe')
        if (-not $isLegacy -and ($owner.Name -ne 'tokzip-client.exe' -or $owner.ExecutablePath -ne $ClientExe)) {
            $state.Reason = '监听者并非所选 TokZip，请手动核实'
            return $state
        }
        $state.Id = [int]$owner.ProcessId
        if (-not $isLegacy) { $state.Status = 'ReadOnly' }
        $state.Reason = '未确认配置、运行目录或管理地址，请手动核实'
        try { $profileInfo = Get-ClientProfile $owner } catch { return $state }
        if (-not $script:ConfigMatches -or -not $profileInfo -or $profileInfo.Config -ne $ClientCfg) { return $state }
        $requiresRuntimeDir = -not $isLegacy -and $DataDir -ne $DefaultDataDir
        if (($requiresRuntimeDir -or $profileInfo.RuntimeDir) -and $profileInfo.RuntimeDir -ne $DataDir) {
            $state.Reason = '未确认匹配的 -data-dir，请手动核实运行目录'
            return $state
        }
        $state.Legacy = $isLegacy
        $state.Status = 'Ready'
        $state.Reason = ''
    } catch {
        $state.Status = 'Blocked'
    }
    return $state
}

function Get-MonitorStats {
    $script:ClientState = Get-TokZipClientState
    $script:LastStats = $null
    if ($script:ClientState.Status -in 'Ready','ReadOnly') {
        try {
            $stats = Invoke-RestMethod -Uri "$AdminUrl/stats?limit=200" -TimeoutSec 2 -MaximumRedirection 0 -ErrorAction Stop
            if ($stats.effective_mode -and $null -ne $stats.total_requests) {
                Update-RequestHistory -Stats $stats
                $script:LastStats = $stats
                return $stats
            }
        } catch {}
        $script:ClientState.Status = 'ReadOnly'
        $script:ClientState.Reason = '未获得有效统计，请刷新后重试'
    }
    Reset-ClientSession
    return $null
}

function Test-TokZipControl {
    if ($Once -or -not $script:LastStats -or $script:ClientState.Status -ne 'Ready') { return $false }
    $current = Get-TokZipClientState
    return ($current.Status -eq 'Ready' -and $current.Id -eq $script:ClientState.Id -and $current.Legacy -eq $script:ClientState.Legacy)
}

function Ensure-TokZipClientOnline {
    $stats = Get-MonitorStats
    if ($stats -and $script:ClientState.Status -eq 'Ready') {
        $clientLabel = if ($script:ClientState.Legacy) { 'AGY 旧版兼容' } else { 'TokZip' }
        Add-MonitorEvent "$clientLabel 客户端已在运行 (PID $($script:ClientState.Id))" 'OK'
        return $true
    }
    if ($Once -or $NoAutoStart -or $script:ClientState.Status -ne 'Idle') {
        Add-MonitorEvent "只读：$($script:ClientState.Reason)" 'WARN'
        return $false
    }
    if (-not (Test-Path -LiteralPath $ClientExe) -or -not (Test-Path -LiteralPath $ClientCfg)) {
        Add-MonitorEvent "找不到 tokzip-client.exe 或 config.json ($DataDir)" 'ERR'
        return $false
    }
    if ((Get-TokZipClientState).Status -ne 'Idle') {
        Add-MonitorEvent '端口归属已变化，已取消启动，请手动核实' 'WARN'
        return $false
    }
    $clientLog = if ($DataDir -ne $DefaultDataDir) { 'tokzip-client.log' } else { 'client.log' }
    try {
        $clientArgs = '-config "{0}"' -f $ClientCfg
        if ($DataDir -ne $DefaultDataDir) { $clientArgs += ' -data-dir "{0}"' -f ($DataDir -replace '(\\+)$', '$1$1') }
        $cmdLine = '"{0}" {1}' -f $ClientExe, $clientArgs
        $spawnPid = Invoke-DetachedProcess -CommandLine $cmdLine -WorkingDirectory $DataDir
        if ($spawnPid -eq 0) {
            if ((Get-TokZipClientState).Status -ne 'Idle') { throw 'Port in use' }
            $child = Start-Process -FilePath $ClientExe -ArgumentList $clientArgs -WorkingDirectory $DataDir -WindowStyle Hidden -PassThru -ErrorAction Stop
            $spawnPid = $child.Id
        }
    } catch {
        Add-MonitorEvent "未能启动所选 TokZip 客户端，请检查 $clientLog" 'ERR'
        return $false
    }
    $deadline = (Get-Date).AddSeconds(4)
    while ((Get-Date) -lt $deadline) {
        Start-Sleep -Milliseconds 200
        if ((Get-MonitorStats) -and $script:ClientState.Status -eq 'Ready' -and -not $script:ClientState.Legacy -and $script:ClientState.Id -eq $spawnPid) {
            Add-MonitorEvent "已按需拉起 TokZip 客户端 (PID $spawnPid)" 'OK'
            return $true
        }
    }
    Add-MonitorEvent "拉起 tokzip-client 超时，请检查 $clientLog" 'ERR'
    return $false
}

function Get-ClientProxyStatus {
    if ($MonitorOnly) {
        return [pscustomobject]@{ Running = $false; OnListen = 0; OnUpstream = 0; ShortText = '仅监控'; Color = 'Gray' }
    }
    if ($TargetExe) {
        $baseName = [System.IO.Path]::GetFileNameWithoutExtension($TargetExe)
        $tracked = @(Get-Process -Name $baseName -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $TargetExe })
    } else {
        $tracked = @(Get-Process -Name 'language_server','language_server_windows_x64','language_server_windows_arm64' -ErrorAction SilentlyContinue)
    }

    if ($tracked.Count -eq 0) {
        return [pscustomobject]@{
            Running      = $false
            OnListen     = 0
            OnUpstream   = 0
            ShortText    = if (Test-Path -LiteralPath $LaunchExe) { '未运行(按A启)' } else { '未运行(无启动器)' }
            Color        = 'DarkGray'
        }
    }

    $pids = @($tracked | ForEach-Object { $_.Id } | Select-Object -Unique)
    $cListen = 0
    $cUpstream = 0
    try {
        $conns = @(Get-NetTCPConnection -State Established -ErrorAction Stop | Where-Object { $pids -contains $_.OwningProcess })
        foreach ($connection in $conns) {
            $peer = $connection.RemoteAddress -replace '^::ffff:', ''
            if ($connection.RemotePort -eq $script:ListenPort -and $peer -eq $script:ListenAddress) {
                $cListen++
            } elseif ($script:UpstreamAddress -and $connection.RemotePort -eq $script:UpstreamPort -and $peer -eq $script:UpstreamAddress) {
                $cUpstream++
            }
        }
    } catch {
        return [pscustomobject]@{ Running = $true; OnListen = 0; OnUpstream = 0; ShortText = '无法核实连接'; Color = 'Yellow' }
    }

    if ($cListen -gt 0 -and $cUpstream -eq 0) {
        return [pscustomobject]@{
            Running    = $true
            OnListen   = $cListen
            OnUpstream = $cUpstream
            ShortText  = "已接$($script:ListenPort)(${cListen}连)"
            Color      = 'Green'
        }
    }
    if ($cListen -gt 0 -and $cUpstream -gt 0) {
        return [pscustomobject]@{
            Running    = $true
            OnListen   = $cListen
            OnUpstream = $cUpstream
            ShortText  = "混合($($script:ListenPort):${cListen}/$($script:UpstreamPort):${cUpstream})"
            Color      = 'Yellow'
        }
    }
    if ($cUpstream -gt 0) {
        return [pscustomobject]@{
            Running    = $true
            OnListen   = $cListen
            OnUpstream = $cUpstream
            ShortText  = "仍走$($script:UpstreamPort)(${cUpstream}连)"
            Color      = 'Yellow'
        }
    }
    return [pscustomobject]@{
        Running    = $true
        OnListen   = 0
        OnUpstream = 0
        ShortText  = '在线(0活跃连)'
        Color      = 'Gray'
    }
}

function Convert-RelayHealthItem {
    param([object]$Item, [string]$FallbackName = 'default')
    $name = [string](Get-PropValue $Item 'name' $FallbackName)
    $ok = [bool](Get-PropValue $Item 'ok' $false)
    $errTxt = [string](Get-PropValue $Item 'error' '')
    $cBytes = [double](Get-PropValue $Item 'cache_bytes' 0)
    $rawB = [double](Get-PropValue $Item 'raw_bytes' 0)
    $wireB = [double](Get-PropValue $Item 'wire_bytes' 0)
    return [pscustomobject]@{
        Name          = $name
        Ok            = $ok
        CacheMB       = [math]::Round(($cBytes / 1048576.0), 2)
        Chunks        = [int](Get-PropValue $Item 'cache_chunks' 0)
        Missing428    = [int](Get-PropValue $Item 'missing_reqs' 0)
        Reqs          = [int](Get-PropValue $Item 'reqs' 0)
        RawMB         = [math]::Round(($rawB / 1048576.0), 2)
        WireMB        = [math]::Round(($wireB / 1048576.0), 2)
        RecipesCached = [int](Get-PropValue $Item 'recipes_cached' 0)
        LatencyMs     = [int64](Get-PropValue $Item 'latency_ms' 0)
        Err           = if ($errTxt) { $errTxt } elseif (-not $ok) { '异常' } else { '' }
    }
}

function Invoke-RelayHealthProbe {
    if (-not (Test-TokZipControl)) {
        Add-MonitorEvent '未确认所选实例，只读模式不执行中继体检' 'WARN'
        return
    }
    $endpointItems = $null
    try {
        $rh = Invoke-RestMethod -Uri "$AdminUrl/relay-health" -TimeoutSec 6 -MaximumRedirection 0 -ErrorAction Stop
        if ($rh) {
            if ($rh -is [System.Array]) {
                $endpointItems = @($rh)
            } elseif ($rh.PSObject.Properties['relays']) {
                $endpointItems = @($rh.relays)
            } elseif ($rh.PSObject.Properties['results']) {
                $endpointItems = @($rh.results)
            } elseif ($rh.PSObject.Properties['name']) {
                $endpointItems = @($rh)
            }
        }
    } catch {
        $endpointItems = $null
    }

    if ($null -ne $endpointItems -and $endpointItems.Count -gt 0) {
        $parsed = @()
        foreach ($it in $endpointItems) {
            $parsed += (Convert-RelayHealthItem -Item $it)
        }
        $script:LastVpsChecks = $parsed
        $script:LastVpsTime   = Get-Date -Format 'HH:mm:ss'
        Add-MonitorEvent "已完成中继缓存体检 ($($parsed.Count) 节点)" 'OK'
        return
    }

    $script:LastVpsChecks = @()
    $script:LastVpsTime = ''
    Add-MonitorEvent '客户端未返回中继体检结果，请检查客户端版本或连接' 'WARN'
}

function Set-CursorVisibleSafe {
    param([bool]$Visible)
    if ($Once -or [Console]::IsOutputRedirected) { return }
    try { [Console]::CursorVisible = $Visible } catch {}
}

function Reset-MonitorViewport {
    $script:LastFrameText = ''
    $script:LastRenderedLines = 0
    if ($Once -or [Console]::IsOutputRedirected) { return }
    try { Clear-Host } catch {}
}

function Invoke-OpenWebDashboardHotkey {
    if (-not (Test-TokZipControl)) {
        Add-MonitorEvent '未确认所选实例，已取消打开看板' 'WARN'
        return $false
    }
    $ok200 = $false
    try {
        $resp = Invoke-WebRequest -Uri "$AdminUrl/" -Method Head -UseBasicParsing -TimeoutSec 2 -MaximumRedirection 0 -ErrorAction Stop
        if ($resp -and [int]$resp.StatusCode -eq 200) {
            $ok200 = $true
        }
    } catch {
        $ok200 = $false
    }
    if ($ok200 -and (Test-TokZipControl)) {
        try {
            Start-Process "$AdminUrl/"
            Add-MonitorEvent "已在默认浏览器打开 Web 看板 ($AdminUrl/)" 'OK'
            return $true
        } catch {
            Add-MonitorEvent ("打开浏览器失败: {0}" -f $_.Exception.Message) 'WARN'
        }
    } else {
        Add-MonitorEvent "Web 看板暂不可用，请确认 tokzip-client 已启动 ($AdminUrl/)" 'INFO'
    }
    return $false
}

function Open-MonitorDashboard {
    if ($Once) { return $false }
    if (-not (Ensure-TokZipClientOnline)) { return $false }
    return (Invoke-OpenWebDashboardHotkey)
}

function Invoke-LaunchTargetHotkey {
    if ($MonitorOnly) { return }
    if (-not (Test-TokZipControl)) {
        Add-MonitorEvent '未确认所选实例，已取消启动，请手动核实' 'WARN'
        return
    }
    $desk = Get-ClientProxyStatus
    if ($desk.Running -and $desk.OnUpstream -gt 0 -and $desk.OnListen -eq 0) {
        Reset-MonitorViewport
        Set-CursorVisibleSafe -Visible $true
        Write-Host ""
        Write-Host ("[提示] 检测到目标客户端仍在端口 {0} 运行（单实例应用可能会复用旧窗口）。" -f $script:UpstreamPort) -ForegroundColor Yellow
        Write-Host "       请先自行关闭旧窗口，再按 [Y] 启动（或按其他键取消）。继续启动吗？[Y/N]" -ForegroundColor Yellow
        $k = [Console]::ReadKey($true)
        Reset-MonitorViewport
        Set-CursorVisibleSafe -Visible $false
        if ([char]::ToUpperInvariant($k.KeyChar) -ne 'Y') {
            Add-MonitorEvent '已取消启动目标程序' 'INFO'
            return
        }
    }
    if (-not (Test-Path -LiteralPath $LaunchExe)) {
        Add-MonitorEvent "未找到启动器 tokzip-launch.exe ($DataDir)" 'ERR'
        return
    }
    $launchArgs = '--no-start --fallback-proxy= --client-dir "{0}" --proxy "{1}"' -f ($DataDir -replace '(\\+)$', '$1$1'), $script:ProxyUrl
    $targetLabel = 'Antigravity'
    $workDir = $DataDir
    if ($TargetExe) {
        if (-not (Test-Path -LiteralPath $TargetExe)) {
            Add-MonitorEvent "未找到指定的目标程序: $TargetExe" 'ERR'
            return
        }
        $launchArgs += ' --exec "{0}"' -f $TargetExe
        $workDir = Split-Path -Parent $TargetExe
        if (-not $workDir) { $workDir = $DataDir }
        $targetLabel = [System.IO.Path]::GetFileName($TargetExe)
    }
    if (-not (Test-TokZipControl)) {
        Add-MonitorEvent '监听实例已变化，已取消启动，请刷新后重试' 'WARN'
        return
    }
    $launcher = $null
    try {
        $launcher = Start-Process -FilePath $LaunchExe -ArgumentList $launchArgs -WorkingDirectory $workDir -WindowStyle Hidden -PassThru -ErrorAction Stop
        if (-not $launcher.WaitForExit(6000)) {
            Add-MonitorEvent '启动器未及时返回，请手动核实，不要重复启动' 'WARN'
        } elseif ($null -eq $launcher.ExitCode -or $launcher.ExitCode -ne 0) {
            Add-MonitorEvent "启动器未确认启动 $targetLabel (退出码 $($launcher.ExitCode))" 'ERR'
        } else {
            Add-MonitorEvent "启动器已提交 $targetLabel 启动请求，请核实连接状态" 'INFO'
        }
    } catch {
        Add-MonitorEvent "启动器调用失败，未确认启动 $targetLabel" 'ERR'
    } finally {
        if ($launcher) { $launcher.Dispose() }
    }
}

function Set-MonitorMode {
    param([ValidateSet('auto','broadband-dedup','satellite','metered','bypass','satellite-lossless')][string]$TargetMode)
    $previousId = $script:LastClientId
    $previousStart = $script:LastClientStartedAt
    if (-not (Test-TokZipControl) -or -not (Get-MonitorStats) -or $previousId -ne $script:LastClientId -or
        $previousStart -cne $script:LastClientStartedAt -or -not (Test-TokZipControl)) {
        Add-MonitorEvent '未确认所选实例或客户端已变化，已取消切换' 'WARN'
        return
    }
    try {
        $null = Invoke-RestMethod -Uri "$AdminUrl/mode?set=$TargetMode" -Method Post -TimeoutSec 4 -MaximumRedirection 0 -ErrorAction Stop
    } catch {
        Add-MonitorEvent '未收到模式变更确认，请刷新查看实际状态' 'WARN'
        return
    }
    $stats = Get-MonitorStats
    if ($stats -and $script:ClientState.Status -eq 'Ready' -and $previousId -eq $script:LastClientId -and
        $previousStart -ceq $script:LastClientStartedAt -and $stats.mode.override -eq $TargetMode) {
        Add-MonitorEvent "已设置 $TargetMode，实际模式 $($stats.effective_mode)" 'OK'
    } else {
        Add-MonitorEvent '未能核实模式变更，请刷新查看实际状态' 'WARN'
    }
}

function Invoke-SwitchModeHotkey {
    if (-not (Test-TokZipControl)) {
        Add-MonitorEvent '未确认所选实例，当前只读' 'WARN'
        return
    }
    Reset-MonitorViewport
    Set-CursorVisibleSafe -Visible $true
    Write-Host ""
    Write-Host "=== 选择 TokZip 运行模式 ===" -ForegroundColor Cyan
    Write-Host "  [1] auto               (自动感知网络切换)" -ForegroundColor White
    Write-Host "  [2] broadband-dedup    (地面宽带大请求无损去重)" -ForegroundColor White
    Write-Host "  [3] satellite          (高延迟弱网强压缩+图瘦身)" -ForegroundColor White
    Write-Host "  [4] metered            (热点/计费省流模式)" -ForegroundColor White
    Write-Host "  [5] bypass             (纯直通不经中继)" -ForegroundColor White
    Write-Host "  [6] satellite-lossless (弱网无损去重不改图片)" -ForegroundColor White
    Write-Host "  [0] 取消并返回" -ForegroundColor Gray
    $k = [Console]::ReadKey($true)
    $map = @{
        '1' = 'auto'
        '2' = 'broadband-dedup'
        '3' = 'satellite'
        '4' = 'metered'
        '5' = 'bypass'
        '6' = 'satellite-lossless'
    }
    $ch = [string]$k.KeyChar
    Reset-MonitorViewport
    Set-CursorVisibleSafe -Visible $false
    if (-not $map.ContainsKey($ch)) {
        Add-MonitorEvent '已取消模式切换' 'INFO'
        return
    }
    Set-MonitorMode $map[$ch]
}

function Invoke-GracefulExitMenu {
    Reset-MonitorViewport
    Set-CursorVisibleSafe -Visible $true
    Write-Host ""
    Write-Host "=== 退出 TokZip 监控台确认 ===" -ForegroundColor Cyan
    Write-Host "  [1/回车] 仅退出监控台，不改变后台进程" -ForegroundColor Green
    Write-Host "  如需停止客户端，请手动确认进程及配置归属后操作。" -ForegroundColor Yellow
    Write-Host "  [0] 取消并返回监控" -ForegroundColor Gray
    while ($true) {
        $k = [Console]::ReadKey($true)
        if ($k.Key -eq [ConsoleKey]::Escape -or $k.KeyChar -eq '0') {
            Reset-MonitorViewport
            Set-CursorVisibleSafe -Visible $false
            return 'cancel'
        }
        if ($k.KeyChar -eq '1' -or $k.Key -eq [ConsoleKey]::Enter) {
            return 'keep'
        }
    }
}

function Build-DetailRowLine {
    param([object]$Rec)

    $t = Pad-DisplayRight -Text ([string](Get-PropValue $Rec 'time' '--:--:--')) -Cols 8
    $via = Pad-DisplayRight -Text (Format-ShortVia -Via ([string](Get-PropValue $Rec 'via' ''))) -Cols 8
    $path = Pad-DisplayRight -Text (Format-ShortPath -Path ([string](Get-PropValue $Rec 'path' ''))) -Cols 12

    $rawB = [double](Get-PropValue $Rec 'raw_bytes' 0)
    $wireB = [double](Get-PropValue $Rec 'wire_bytes' 0)
    $bytesStr = "{0}->{1}" -f (Format-HumanBytes -Bytes $rawB), (Format-HumanBytes -Bytes $wireB)
    $bytesCol = Pad-DisplayRight -Text $bytesStr -Cols 13

    $ratio = [double](Get-PropValue $Rec 'saved_ratio' 0)
    $ratioCol = Pad-DisplayLeft -Text ("{0:N1}%" -f $ratio) -Cols 6

    $reused = [int](Get-PropValue $Rec 'reused_chunks' 0)
    $newC = [int](Get-PropValue $Rec 'new_chunks' 0)
    $dHit = [bool](Get-PropValue $Rec 'recipe_delta_hit' $false)
    $hHit = [bool](Get-PropValue $Rec 'header_dedup_hit' $false)
    $dMark = if ($dHit) { 'Δ' } elseif ($hHit) { 'H' } else { '' }
    $chunkTxt = if ($reused -eq 0 -and $newC -eq 0 -and (-not $dHit) -and (-not $hHit)) { '-' } else { "{0}/{1}{2}" -f $reused, $newC, $dMark }
    $chunkCol = Pad-DisplayRight -Text $chunkTxt -Cols 9

    $elMs = [int64](Get-PropValue $Rec 'elapsed_ms' 0)
    $ttfbMs = [int64](Get-PropValue $Rec 'ttfb_ms' 0)
    $latTxt = "{0}/{1}" -f (Format-MsCompact -Ms $elMs), (Format-MsCompact -Ms $ttfbMs)
    $latCol = Pad-DisplayRight -Text $latTxt -Cols 15

    $status = [int](Get-PropValue $Rec 'status' 0)
    $stTxt = if ($status -gt 0) { [string]$status } else { 'ERR' }
    $stCol = Pad-DisplayRight -Text $stTxt -Cols 4

    $viaRaw = [string](Get-PropValue $Rec 'via' '')
    $rowColor = 'Gray'
    if ($status -ge 400 -or $status -le 0) {
        $rowColor = 'Red'
    } elseif ($viaRaw -match 'fail|err') {
        $rowColor = 'Yellow'
    } elseif ($ratio -ge 90.0) {
        $rowColor = 'Green'
    } elseif ($ratio -ge 50.0) {
        $rowColor = 'Cyan'
    }

    $text = "  $t $via $path $bytesCol $ratioCol $chunkCol $latCol $stCol"
    return (New-DisplayLine -Text $text -Color $rowColor)
}

function Get-DetailTableHeaderLine {
    $c1 = Pad-DisplayRight -Text '时间' -Cols 8
    $c2 = Pad-DisplayRight -Text '路由' -Cols 8
    $c3 = Pad-DisplayRight -Text '接口' -Cols 12
    $c4 = Pad-DisplayRight -Text '原始->实传' -Cols 13
    $c5 = Pad-DisplayLeft  -Text '省流%' -Cols 6
    $c6 = Pad-DisplayRight -Text '块(命/新)' -Cols 9
    $c7 = Pad-DisplayRight -Text '耗时(总含AI/首)' -Cols 15
    $c8 = Pad-DisplayRight -Text '状态' -Cols 4
    return (New-DisplayLine -Text "  $c1 $c2 $c3 $c4 $c5 $c6 $c7 $c8" -Color 'DarkGray')
}

function Get-FilteredHistoryNewestFirst {
    $items = New-Object System.Collections.Generic.List[object]
    for ($i = $script:ReqHistory.Count - 1; $i -ge 0; $i--) {
        $r = $script:ReqHistory[$i]
        if ($script:FilterMode -eq 'all' -or (Test-IsInferenceRecord -Rec $r)) {
            $items.Add($r)
        }
    }
    return $items.ToArray()
}

function Render-MonitorDashboard {
    param([switch]$SkipPoll)

    $isPlainMode = ($Once -or [Console]::IsOutputRedirected)
    $winSize = Get-ConsoleSize
    $winWidth = $winSize.Width
    $winHeight = $winSize.Height
    $maxLineCols = if ([Console]::IsOutputRedirected) {
        90
    } elseif ($Once) {
        [math]::Min(90, [math]::Max(40, $winWidth - 1))
    } else {
        [math]::Max(40, $winWidth - 1)
    }
    $maxLines = [math]::Max(15, $winHeight - 1)

    $nowStr = Get-Date -Format 'HH:mm:ss'
    if ($SkipPoll -and $null -ne $script:LastStats) {
        $st = $script:LastStats
    } else {
        $st = Get-MonitorStats
    }

    $canControl = $st -and $script:ClientState.Status -eq 'Ready'
    $desk = if ($canControl -or $MonitorOnly) { Get-ClientProxyStatus } else { [pscustomobject]@{ ShortText = '未核实'; Color = 'Yellow' } }

    $runTag = if ($script:Paused) { '[已暂停-按空格恢复]' } else { '[运行中]' }
    $runColor = if ($script:Paused) { 'Yellow' } else { 'Green' }
    $viewTag = if ($script:ViewMode -eq 'detail') { '[明细]' } else { '[总览]' }
    $filterTag = if ($script:FilterMode -eq 'all') { '[全部]' } else { '[仅推理]' }

    $topLines = New-Object System.Collections.Generic.List[object]
    $title = if ($script:ClientState.Legacy) { '[TokZip 旧版兼容] ' } else { '[TokZip 监控台] ' }
    $topLines.Add((New-SegmentedLine -Segments @(
        [pscustomobject]@{ Text = $title; Color = 'Cyan' },
        [pscustomobject]@{ Text = ("{0} ({1}s) | " -f $nowStr, $TickSeconds); Color = 'Gray' },
        [pscustomobject]@{ Text = $runTag; Color = $runColor },
        [pscustomobject]@{ Text = " | 视图:$viewTag | 过滤:$filterTag"; Color = 'White' }
    )))

    $sepWidth = [math]::Min(88, $maxLineCols)
    $topLines.Add((New-DisplayLine -Text ('=' * $sepWidth) -Color 'DarkCyan'))

    $tunnelSeg = if ($canControl) {
        [pscustomobject]@{ Text = ("在线(PID {0})" -f $script:ClientState.Id); Color = 'Green' }
    } elseif ($script:ClientState.Status -ne 'Idle') {
        [pscustomobject]@{ Text = '只读'; Color = 'Yellow' }
    } else {
        [pscustomobject]@{ Text = '离线(按R重试)'; Color = 'Red' }
    }
    $upModeTxt = if ($script:UpstreamIsDirect) { 'direct直连' } else { "SOCKS5(:$($script:UpstreamPort))" }
    $topLines.Add((New-SegmentedLine -Segments @(
        [pscustomobject]@{ Text = ("  隧道(:{0}): " -f $script:ListenPort); Color = 'Gray' },
        $tunnelSeg,
        [pscustomobject]@{ Text = ' | 客户端: '; Color = 'Gray' },
        [pscustomobject]@{ Text = $desk.ShortText; Color = $desk.Color },
        [pscustomobject]@{ Text = " | 上游: $upModeTxt"; Color = 'Gray' }
    )))
    if (-not $canControl) {
        $topLines.Add((New-DisplayLine -Text ("  只读：{0}" -f $script:ClientState.Reason) -Color 'Yellow'))
    }

    if ($st) {
        $effMode = [string](Get-PropValue $st 'effective_mode' '')
        $modeObj = Get-PropValue $st 'mode' $null
        $osMode = if ($modeObj) { [string](Get-PropValue $modeObj 'effective_mode' '-') } else { '-' }
        if (-not $effMode) { $effMode = $osMode }
        $overrideMode = if ($modeObj) { [string](Get-PropValue $modeObj 'override' 'auto') } else { 'auto' }
        $rtoMs = if ($modeObj) { [int](Get-PropValue $modeObj 'initial_rto_ms' 0) } else { 0 }
        $minKB = if ((Get-PropValue $st 'broadband_min_bytes' 0) -gt 0) {
            [math]::Round(([double]$st.broadband_min_bytes / 1024.0), 0)
        } else { 64 }
        $activeRelay = [string](Get-PropValue $st 'active_relay' '')
        if (-not $activeRelay) { $activeRelay = '无(直通)' }
        $proxyHost = [string](Get-PropValue $st 'active_proxy_host' '')
        if (-not $proxyHost) { $proxyHost = if ($script:UpstreamIsDirect) { 'direct' } else { '自动' } }
        $relayHealthy = [bool](Get-PropValue $st 'relay_healthy' $false)
        $cbRem = [int64](Get-PropValue $st 'circuit_open_rem_sec' 0)
        $healthTxt = if ($relayHealthy) { '健康' } else { "熔断${cbRem}s" }
        $healthCol = if ($relayHealthy) { 'Green' } else { 'Yellow' }
        $accelCnt = [int64](Get-PropValue $st 'accelerated_requests' 0)
        $passCnt = [int64](Get-PropValue $st 'passthrough_conns' 0)
        $foCnt = [int64](Get-PropValue $st 'fail_open_requests' 0)
        $foCol = if ($foCnt -gt 0) { 'Yellow' } else { 'Gray' }

        $topLines.Add((New-DisplayLine -Text ("  模式: {0} (OS={1}, override={2}, RTO={3}ms) | 宽带阈值={4}KB" -f `
            $effMode, $osMode, $overrideMode, $rtoMs, $minKB) -Color 'Gray'))
        $topLines.Add((New-SegmentedLine -Segments @(
            [pscustomobject]@{ Text = ("  路由: 中继={0}(" -f $activeRelay); Color = 'Gray' },
            [pscustomobject]@{ Text = $healthTxt; Color = $healthCol },
            [pscustomobject]@{ Text = (") | 出口={0} | 加速={1} 透传={2} " -f $proxyHost, $accelCnt, $passCnt); Color = 'Gray' },
            [pscustomobject]@{ Text = ("FO={0}" -f $foCnt); Color = $foCol }
        )))
    } else {
        $topLines.Add((New-DisplayLine -Text ("  模式: 等待管理端口 ({0}) 响应..." -f $AdminUrl) -Color 'Yellow'))
        $topLines.Add((New-DisplayLine -Text '  路由: 可按 [R] 立即重试，或确认 tokzip-client.exe 正常运行' -Color 'DarkGray'))
    }

    $footerLines = New-Object System.Collections.Generic.List[object]
    $footerLines.Add((New-DisplayLine -Text ('-' * $sepWidth) -Color 'DarkCyan'))
    $footerLines.Add((New-DisplayLine -Text '  [Space/P]暂停 [D]总览/明细 [F]仅推理/全部 [上下/JK/Pg]翻页 [W]网页看板' -Color 'White'))
    $controls = if (-not $canControl) { '实例未就绪，启动与控制已禁用' } elseif ($MonitorOnly -or -not (Test-Path -LiteralPath $LaunchExe)) { '[H]中继体检 [M]切模式' } else { '[A]启动应用 [H]中继体检 [M]切模式' }
    $footerLines.Add((New-DisplayLine -Text "  $controls [R]刷新 [Q]仅退出监控" -Color 'White'))
    if ($Once) { $footerLines.Clear() }

    $middleBudget = [math]::Max(0, $maxLines - $topLines.Count - $footerLines.Count)
    $middleLines = New-Object System.Collections.Generic.List[object]
    $filtered = @(Get-FilteredHistoryNewestFirst)

    if ($script:ViewMode -eq 'detail') {
        $pageRows = [math]::Max(1, $middleBudget - 3)
        if ($script:RecentEvents.Count -eq 0) {
            $pageRows = [math]::Max(1, $middleBudget - 2)
        }
        $script:LastPageRows = $pageRows

        $totalFiltered = $filtered.Count
        $maxOffset = [math]::Max(0, $totalFiltered - $pageRows)
        if ($script:DetailScrollOffset -gt $maxOffset) { $script:DetailScrollOffset = $maxOffset }
        if ($script:DetailScrollOffset -lt 0) { $script:DetailScrollOffset = 0 }

        $startIdx = $script:DetailScrollOffset
        $endIdx = [math]::Min($totalFiltered - 1, $startIdx + $pageRows - 1)
        $rangeTxt = if ($totalFiltered -gt 0) { "{0}-{1}/{2}" -f ($startIdx + 1), ($endIdx + 1), $totalFiltered } else { "0/0" }

        $middleLines.Add((New-DisplayLine -Text (Format-SectionDivider -Title ("请求明细 {0} 显示 {1} (历史缓存 {2}/200)" -f `
            $filterTag, $rangeTxt, $script:ReqHistory.Count) -TotalCols $sepWidth) -Color 'Cyan'))
        $middleLines.Add((Get-DetailTableHeaderLine))

        if ($totalFiltered -eq 0) {
            $hint = if ($script:ReqHistory.Count -gt 0 -and $script:FilterMode -eq 'inference') {
                '  (当前 [仅推理] 视图暂无记录，可按 [F] 切换至 [全部])'
            } else {
                "  (暂无请求记录，等待 AI 客户端流量经过 :$($script:ListenPort)...)"
            }
            $middleLines.Add((New-DisplayLine -Text $hint -Color 'DarkGray'))
        } else {
            for ($i = $startIdx; $i -le $endIdx; $i++) {
                $middleLines.Add((Build-DetailRowLine -Rec $filtered[$i]))
            }
        }

        if ($script:RecentEvents.Count -gt 0 -and ($middleLines.Count -lt $middleBudget)) {
            $lastEv = $script:RecentEvents[$script:RecentEvents.Count - 1]
            $middleLines.Add((New-DisplayLine -Text ("  最新事件: {0}" -f $lastEv) -Color 'DarkGray'))
        }
    } else {
        if ($st) {
            $infReqs   = [int64](Get-PropValue $st 'inference_requests' 0)
            $totReqs   = [int64](Get-PropValue $st 'total_requests' 0)
            $rawB      = [double](Get-PropValue $st 'total_raw_bytes' 0)
            $wireB     = [double](Get-PropValue $st 'total_wire_bytes' 0)
            $savedB    = [double](Get-PropValue $st 'saved_bytes' 0)
            if ($savedB -le 0 -and $rawB -gt $wireB) { $savedB = $rawB - $wireB }
            $rawMB     = [math]::Round(($rawB / 1048576.0), 2)
            $wireMB    = [math]::Round(($wireB / 1048576.0), 2)
            $savedMB   = [math]::Round((Get-PropValue $st 'saved_mb' ($savedB / 1048576.0)), 2)
            $pct       = [math]::Round([double](Get-PropValue $st 'saved_percent' 0), 1)
            $ampTxt    = if ($rawB -gt 0 -and $wireB -gt 0) { "{0:N1}x" -f ($rawB / $wireB) } else { '-' }

            $warmTxt = Format-WarmSummary $st

            $coldTxt = Format-ColdSummary
            $hitPct    = [math]::Round([double](Get-PropValue $st 'chunk_hit_percent' 0), 1)
            $deltaHits = [int64](Get-PropValue $st 'recipe_delta_hits' 0)
            $hdrHits   = [int64](Get-PropValue $st 'header_dedup_hits' 0)
            $slimImgs  = [int64](Get-PropValue $st 'slimmed_images' 0)
            $foReqs    = [int64](Get-PropValue $st 'fail_open_requests' 0)

            $downRawB  = [double](Get-PropValue $st 'downlink_raw_bytes' 0)
            $downWireB = [double](Get-PropValue $st 'downlink_wire_bytes' 0)
            $downPct   = [math]::Round([double](Get-PropValue $st 'downlink_saved_percent' 0), 1)
            $avgTtfb   = [int64](Get-PropValue $st 'avg_ttfb_ms' 0)
            if ($avgTtfb -le 0) {
                $ttSum = [int64]0
                $ttCnt = 0
                foreach ($hr in $script:ReqHistory) {
                    $tm = [int64](Get-PropValue $hr 'ttfb_ms' 0)
                    if ($tm -gt 0) {
                        $ttSum += $tm
                        $ttCnt++
                    }
                }
                if ($ttCnt -gt 0) { $avgTtfb = [int64][math]::Round($ttSum / $ttCnt) }
            }
            $ttfbShow = Format-MsCompact -Ms $avgTtfb

            $secBB  = $savedB / (3.0 * 1048576.0)
            $secSat = $savedB / (40.0 * 1024.0)

            $middleLines.Add((New-DisplayLine -Text (Format-SectionDivider -Title '汇总加速效果' -TotalCols $sepWidth) -Color 'Cyan'))
            $middleLines.Add((New-DisplayLine -Text ("  上行总览: 推理={0}(总{1}) | {2}->{3} MB | 累计省 {4} MB (省{5}%) | 放大 {6}" -f `
                $infReqs, $totReqs, $rawMB, $wireMB, $savedMB, $pct, $ampTxt) -Color 'Green'))
            $middleLines.Add((New-DisplayLine -Text ("  热缓存(T2+): {0} vs {1} | 块命中{2}% | 差分{3} | 头去重{4}" -f `
                $warmTxt, $coldTxt, $hitPct, $deltaHits, $hdrHits) -Color 'Cyan'))
            $middleLines.Add((New-DisplayLine -Text ("  下行Gzip: {0}->{1} (省{2}%) | Fail-Open:{3} | 图瘦身:{4} | 均TTFB:{5}" -f `
                (Format-HumanBytes -Bytes $downRawB), (Format-HumanBytes -Bytes $downWireB), $downPct, $foReqs, $slimImgs, $ttfbShow) -Color 'Gray'))
            $middleLines.Add((New-DisplayLine -Text ("  估算省时(参考): 省{0}MB -> 宽带(3MB/s)约{1} | 弱网(40KB/s)约{2}" -f `
                $savedMB, (Format-DurationShort -Seconds $secBB), (Format-DurationShort -Seconds $secSat)) -Color 'Gray'))
        }

        if ($script:LastVpsChecks.Count -gt 0) {
            foreach ($v in $script:LastVpsChecks) {
                if ($v.Ok) {
                    $c428 = if ($v.Missing428 -gt 5) { 'Yellow' } else { 'Green' }
                    $latTag = if ($v.LatencyMs -gt 0) { " | $($v.LatencyMs)ms" } else { '' }
                    $middleLines.Add((New-DisplayLine -Text ("  中继[{0}] OK | 缓存{1}MB({2}块) | 428补={3} | 累计{4}->{5}MB{6} ({7})" -f `
                        $v.Name, $v.CacheMB, $v.Chunks, $v.Missing428, $v.RawMB, $v.WireMB, $latTag, $script:LastVpsTime) -Color $c428))
                } else {
                    $middleLines.Add((New-DisplayLine -Text ("  中继[{0}] 失败: {1} ({2})" -f $v.Name, $v.Err, $script:LastVpsTime) -Color 'Red'))
                }
            }
        } else {
            $middleLines.Add((New-DisplayLine -Text '  中继缓存: 按 [H] 体检已配置中继节点的缓存占用与 428 补块状态' -Color 'DarkGray'))
        }

        $evCap = if ($script:RecentEvents.Count -gt 0) { [math]::Min(2, $script:RecentEvents.Count) + 1 } else { 0 }
        $availForPreview = $middleBudget - $middleLines.Count - $evCap
        if ($availForPreview -ge 3) {
            $maxPreviewRows = [math]::Min(6, $availForPreview - 2)
            $middleLines.Add((New-DisplayLine -Text (Format-SectionDivider -Title ("最近请求 (预览 {0}, 共{1}条, 按[D]进明细滚动200条)" -f `
                $filterTag, $filtered.Count) -TotalCols $sepWidth) -Color 'Cyan'))
            $middleLines.Add((Get-DetailTableHeaderLine))
            if ($filtered.Count -eq 0) {
                $middleLines.Add((New-DisplayLine -Text '  (暂无符合过滤条件的请求记录)' -Color 'DarkGray'))
            } else {
                $take = [math]::Min($maxPreviewRows, $filtered.Count)
                for ($i = 0; $i -lt $take; $i++) {
                    $middleLines.Add((Build-DetailRowLine -Rec $filtered[$i]))
                }
            }
        }

        if ($script:RecentEvents.Count -gt 0) {
            $remForEvents = $middleBudget - $middleLines.Count
            if ($remForEvents -ge 2) {
                $middleLines.Add((New-DisplayLine -Text '  最近事件:' -Color 'Gray'))
                $evTake = [math]::Min($remForEvents - 1, [math]::Min(2, $script:RecentEvents.Count))
                $evStart = $script:RecentEvents.Count - $evTake
                for ($ei = $evStart; $ei -lt $script:RecentEvents.Count; $ei++) {
                    $ev = $script:RecentEvents[$ei]
                    $evCol = if ($ev -match '\[ERR\]') { 'Red' } elseif ($ev -match '\[WARN\]') { 'Yellow' } elseif ($ev -match '\[OK\]') { 'Green' } else { 'DarkGray' }
                    $middleLines.Add((New-DisplayLine -Text ("    {0}" -f $ev) -Color $evCol))
                }
            }
        }
    }

    $rawLines = New-Object System.Collections.Generic.List[object]
    foreach ($ln in $topLines) { $rawLines.Add($ln) }
    $maxMid = [math]::Max(0, $maxLines - $topLines.Count - $footerLines.Count)
    for ($i = 0; $i -lt [math]::Min($middleLines.Count, $maxMid); $i++) {
        $rawLines.Add($middleLines[$i])
    }
    foreach ($ln in $footerLines) {
        if ($rawLines.Count -lt $maxLines) {
            $rawLines.Add($ln)
        }
    }

    if ($isPlainMode) {
        foreach ($ln in $rawLines) {
            $segs = @(Format-ConsoleSegments -Segments $ln.Segments -MaxCols $maxLineCols)
            $lineSb = New-Object System.Text.StringBuilder
            foreach ($sg in $segs) {
                $null = $lineSb.Append($sg.Text)
            }
            Write-Host $lineSb.ToString()
        }
        return
    }

    if ($script:UseVT) {
        $sb = New-Object System.Text.StringBuilder
        $null = $sb.Append("$ESC[?2026h$ESC[H")
        for ($i = 0; $i -lt $rawLines.Count; $i++) {
            if ($i -gt 0) {
                $null = $sb.Append("`r`n")
            }
            $segs = @(Format-ConsoleSegments -Segments $rawLines[$i].Segments -MaxCols $maxLineCols)
            $curAnsi = ''
            foreach ($sg in $segs) {
                $ansi = if ($script:AnsiColorMap.ContainsKey($sg.Color)) { $script:AnsiColorMap[$sg.Color] } else { "$ESC[37m" }
                if ($ansi -ne $curAnsi) {
                    $null = $sb.Append($ansi)
                    $curAnsi = $ansi
                }
                $null = $sb.Append($sg.Text)
            }
            $null = $sb.Append("$ESC[0m$ESC[K")
        }
        $null = $sb.Append("$ESC[J$ESC[?2026l")
        $frame = $sb.ToString()
        if ($frame -ceq $script:LastFrameText -and $winWidth -eq $script:LastWinWidth -and $winHeight -eq $script:LastWinHeight) {
            return
        }
        [Console]::Write($frame)
        $script:LastFrameText = $frame
        $script:LastWinWidth = $winWidth
        $script:LastWinHeight = $winHeight
        $script:LastRenderedLines = $rawLines.Count
        return
    }

    $plainSig = New-Object System.Text.StringBuilder
    $paddedRows = New-Object System.Collections.Generic.List[object]
    foreach ($ln in $rawLines) {
        $segs = @(Format-ConsoleSegments -Segments $ln.Segments -MaxCols $maxLineCols -Pad)
        $paddedRows.Add($segs)
        foreach ($sg in $segs) {
            $null = $plainSig.Append($sg.Color).Append(':').Append($sg.Text)
        }
        $null = $plainSig.Append("`n")
    }
    $sigStr = $plainSig.ToString()
    if ($sigStr -ceq $script:LastFrameText -and $winWidth -eq $script:LastWinWidth -and $winHeight -eq $script:LastWinHeight) {
        return
    }
    try {
        for ($i = 0; $i -lt $paddedRows.Count; $i++) {
            [Console]::SetCursorPosition(0, $i)
            foreach ($sg in $paddedRows[$i]) {
                try { [Console]::ForegroundColor = [ConsoleColor]$sg.Color } catch {}
                [Console]::Write($sg.Text)
            }
        }
        $clearTo = [math]::Min($script:LastRenderedLines, $maxLines)
        for ($j = $paddedRows.Count; $j -lt $clearTo; $j++) {
            [Console]::SetCursorPosition(0, $j)
            [Console]::Write((' ' * $maxLineCols))
        }
        [Console]::ResetColor()
        $script:LastFrameText = $sigStr
        $script:LastWinWidth = $winWidth
        $script:LastWinHeight = $winHeight
        $script:LastRenderedLines = $paddedRows.Count
    } catch {}
}

Load-ConfigPorts

if ($Once) {
    Render-MonitorDashboard
    exit 0
}
if ($OpenDashboard) {
    if (Open-MonitorDashboard) { exit 0 }
    Write-Warning $script:RecentEvents[-1]
    exit 1
}

$monMutex = $null
$mutexCreated = $false
try {
    $mutexName = Get-MonitorMutexName $DataDir
    $monMutex = New-Object System.Threading.Mutex($true, $mutexName, [ref]$mutexCreated)
    if (-not $mutexCreated) {
        Write-Host "[提示] 所选实例已有一个 TokZip 监控台窗口正在运行。" -ForegroundColor Yellow
        Start-Sleep -Seconds 2
        exit 0
    }
} catch {
    Write-Warning '无法确认监控台实例锁，请手动检查。'
    exit 1
}

try {
    if (-not $NoAutoStart) {
        $null = Ensure-TokZipClientOnline
    }

    $script:UseVT = Enable-ConsoleVirtualTerminal
    Reset-MonitorViewport
    Set-CursorVisibleSafe -Visible $false

    $forceRender = $true
    $skipNextPoll = $false
    while ($true) {
        $curSize = Get-ConsoleSize
        if ($script:LastWinWidth -gt 0 -and ($curSize.Width -ne $script:LastWinWidth -or $curSize.Height -ne $script:LastWinHeight)) {
            Reset-MonitorViewport
            $forceRender = $true
        }

        if (-not $script:Paused -or $forceRender) {
            $doSkipPoll = ($script:Paused -and $skipNextPoll)
            Render-MonitorDashboard -SkipPoll:$doSkipPoll
            $forceRender = $false
            $skipNextPoll = $false
        }

        $shouldExit = $false
        $waitEnd = (Get-Date).AddSeconds([math]::Max(1, $TickSeconds))
        while ((Get-Date) -lt $waitEnd) {
            if ((-not [Console]::IsInputRedirected) -and (-not [Console]::IsOutputRedirected)) {
                try {
                    while ([Console]::KeyAvailable) {
                        $key = [Console]::ReadKey($true)
                        if ($key.Key -eq [ConsoleKey]::Spacebar) {
                            $script:Paused = -not $script:Paused
                            $skipNextPoll = $script:Paused
                            $forceRender = $true
                            $waitEnd = Get-Date
                            break
                        }
                        if ($key.Key -eq [ConsoleKey]::UpArrow) {
                            if ($script:ViewMode -eq 'detail') {
                                $script:DetailScrollOffset = [math]::Max(0, $script:DetailScrollOffset - 1)
                                $skipNextPoll = $script:Paused
                                $forceRender = $true
                                $waitEnd = Get-Date
                                break
                            }
                            continue
                        }
                        if ($key.Key -eq [ConsoleKey]::DownArrow) {
                            if ($script:ViewMode -eq 'detail') {
                                $script:DetailScrollOffset += 1
                                $skipNextPoll = $script:Paused
                                $forceRender = $true
                                $waitEnd = Get-Date
                                break
                            }
                            continue
                        }
                        if ($key.Key -eq [ConsoleKey]::PageUp) {
                            if ($script:ViewMode -eq 'detail') {
                                $script:DetailScrollOffset = [math]::Max(0, $script:DetailScrollOffset - $script:LastPageRows)
                                $skipNextPoll = $script:Paused
                                $forceRender = $true
                                $waitEnd = Get-Date
                                break
                            }
                            continue
                        }
                        if ($key.Key -eq [ConsoleKey]::PageDown) {
                            if ($script:ViewMode -eq 'detail') {
                                $script:DetailScrollOffset += $script:LastPageRows
                                $skipNextPoll = $script:Paused
                                $forceRender = $true
                                $waitEnd = Get-Date
                                break
                            }
                            continue
                        }

                        switch ([char]::ToUpperInvariant($key.KeyChar)) {
                            'P' {
                                $script:Paused = -not $script:Paused
                                $skipNextPoll = $script:Paused
                                $forceRender = $true
                                $waitEnd = Get-Date
                                break
                            }
                            'D' {
                                $script:ViewMode = if ($script:ViewMode -eq 'summary') { 'detail' } else { 'summary' }
                                $script:DetailScrollOffset = 0
                                Reset-MonitorViewport
                                $skipNextPoll = $script:Paused
                                $forceRender = $true
                                $waitEnd = Get-Date
                                break
                            }
                            'F' {
                                $script:FilterMode = if ($script:FilterMode -eq 'inference') { 'all' } else { 'inference' }
                                $script:DetailScrollOffset = 0
                                Reset-MonitorViewport
                                $skipNextPoll = $script:Paused
                                $forceRender = $true
                                $waitEnd = Get-Date
                                break
                            }
                            'K' {
                                if ($script:ViewMode -eq 'detail') {
                                    $script:DetailScrollOffset = [math]::Max(0, $script:DetailScrollOffset - 1)
                                    $skipNextPoll = $script:Paused
                                    $forceRender = $true
                                    $waitEnd = Get-Date
                                    break
                                }
                            }
                            'J' {
                                if ($script:ViewMode -eq 'detail') {
                                    $script:DetailScrollOffset += 1
                                    $skipNextPoll = $script:Paused
                                    $forceRender = $true
                                    $waitEnd = Get-Date
                                    break
                                }
                            }
                            'W' {
                                $null = Invoke-OpenWebDashboardHotkey
                                $skipNextPoll = $script:Paused
                                $forceRender = $true
                                $waitEnd = Get-Date
                                break
                            }
                            'A' {
                                if ($MonitorOnly) { break }
                                Invoke-LaunchTargetHotkey
                                $skipNextPoll = $script:Paused
                                $forceRender = $true
                                $waitEnd = Get-Date
                                break
                            }
                            'H' {
                                Invoke-RelayHealthProbe
                                $skipNextPoll = $script:Paused
                                $forceRender = $true
                                $waitEnd = Get-Date
                                break
                            }
                            'M' {
                                Invoke-SwitchModeHotkey
                                $skipNextPoll = $false
                                $forceRender = $true
                                $waitEnd = Get-Date
                                break
                            }
                            'R' {
                                $script:LastFrameText = ''
                                if ($null -eq $script:LastStats -and (-not $NoAutoStart)) {
                                    $null = Ensure-TokZipClientOnline
                                }
                                $skipNextPoll = $false
                                $forceRender = $true
                                $waitEnd = Get-Date
                                break
                            }
                            'Q' {
                                $ans = Invoke-GracefulExitMenu
                                if ($ans -eq 'keep') {
                                    Set-CursorVisibleSafe -Visible $true
                                    Write-Host "`n已退出监控台，未停止任何后台进程。" -ForegroundColor Green
                                    $shouldExit = $true
                                    break
                                }
                                $skipNextPoll = $script:Paused
                                $forceRender = $true
                                $waitEnd = Get-Date
                                break
                            }
                        }
                        if ($shouldExit) { break }
                    }
                } catch {}
            }
            if ($shouldExit) { break }
            Start-Sleep -Milliseconds 150
        }
        if ($shouldExit) { break }
    }
} finally {
    Set-CursorVisibleSafe -Visible $true
    if ($monMutex -and $mutexCreated) {
        try { $monMutex.ReleaseMutex() } catch {}
        try { $monMutex.Dispose() } catch {}
    }
}
