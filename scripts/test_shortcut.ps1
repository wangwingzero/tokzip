#Requires -Version 5.1
$ErrorActionPreference = 'Stop'
$generator = Join-Path $PSScriptRoot 'new-shortcut.ps1'
$root = Join-Path ([IO.Path]::GetTempPath()) ('tokzip-shortcut-' + [guid]::NewGuid().ToString('N'))
$dataDir = Join-Path $root '测试 Agent [1]'
$destination = Join-Path $root '17-加速监控台（常驻）.lnk'
$gui = Join-Path $dataDir 'Example Agent.exe'
$shell = New-Object -ComObject WScript.Shell
$checks = 0

function Assert-Shortcut {
    param([bool]$Condition, [string]$Message)
    if (-not $Condition) { throw $Message }
    $script:checks++
}

function Assert-Refused {
    param([scriptblock]$Operation)
    $refused = $false
    try { & $Operation | Out-Null } catch { $refused = $true }
    Assert-Shortcut $refused 'Invalid or conflicting shortcut request was accepted'
}

try {
    $null = [IO.Directory]::CreateDirectory($dataDir)
    foreach ($file in 'tokzip-client.exe','tokzip-launch.exe','Example Agent.exe','config.json') {
        [IO.File]::WriteAllText((Join-Path $dataDir $file), '{}')
    }
    $options = @{ Name = '测试 Agent'; DataDir = $dataDir; OutputPath = $destination }
    & $generator @options -WhatIf | Out-Null
    Assert-Shortcut (-not [IO.File]::Exists($destination)) 'WhatIf must not create a file'
    $result = & $generator @options -TargetExe $gui
    Assert-Shortcut ($result.FullName -eq $destination) 'Expected a single file result'
    $link = $shell.CreateShortcut($destination)
    Assert-Shortcut ($link.TargetPath -eq (Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe')) 'Unexpected shell'
    Assert-Shortcut ($link.WorkingDirectory -eq $dataDir) 'Wrong instance directory'
    $monitor = Join-Path $PSScriptRoot 'monitor.ps1'
    Assert-Shortcut ($link.Arguments.Contains("-File `"$monitor`" -DataDir `"$dataDir`" -TargetExe `"$gui`"")) 'GUI arguments were not quoted correctly'
    Assert-Shortcut ($link.Arguments -notmatch '-Command|-LegacyAgy|-OpenDashboard|-MonitorOnly') 'Extra options leaked into GUI shortcut'
    $original = (Get-FileHash -LiteralPath $destination).Hash
    Assert-Refused { & $generator @options -MonitorOnly }
    Assert-Shortcut ((Get-FileHash -LiteralPath $destination).Hash -eq $original) 'An existing shortcut was overwritten'
    $options.OutputPath = Join-Path $root 'cli.lnk'
    $null = & $generator @options -MonitorOnly
    Assert-Shortcut ($shell.CreateShortcut($options.OutputPath).Arguments.EndsWith(' -MonitorOnly')) 'Missing monitor-only flag'
    $options.OutputPath = Join-Path $root 'web.lnk'
    $null = & $generator @options -OpenDashboard
    Assert-Shortcut ($shell.CreateShortcut($options.OutputPath).Arguments.EndsWith(' -OpenDashboard')) 'Missing dashboard flag'
    $options.OutputPath = Join-Path $root 'legacy.lnk'
    $null = & $generator @options -LegacyAgy
    Assert-Shortcut ($shell.CreateShortcut($options.OutputPath).Arguments.EndsWith(' -LegacyAgy')) 'Legacy compatibility must be opt-in'
    $options.OutputPath = Join-Path $root 'invalid.lnk'
    Assert-Refused { & $generator @options -TargetExe $gui -OpenDashboard }
    Assert-Refused { & $generator @options -TargetExe $gui -MonitorOnly }
    Assert-Refused { & $generator @options -TargetExe (Join-Path $dataDir 'absent.exe') }
    Assert-Refused { & $generator @options -TargetExe (Join-Path $dataDir 'config.json') }
    Assert-Refused { & $generator -Name '..\other' -DataDir $dataDir -OutputPath $options.OutputPath }
    Assert-Refused { & $generator -Name 'test' -DataDir $root -OutputPath $options.OutputPath }
    Assert-Refused { & $generator -Name 'test' -DataDir $dataDir -OutputPath (Join-Path $root 'other.txt') }
    Assert-Shortcut (-not [IO.File]::Exists($options.OutputPath)) 'An invalid request left a shortcut behind'
    Write-Output "PASS: $checks shortcut checks"
} finally {
    $tempRoot = [IO.Path]::GetFullPath([IO.Path]::GetTempPath()).TrimEnd('\')
    $resolved = [IO.Path]::GetFullPath($root)
    if ([IO.Path]::GetDirectoryName($resolved) -eq $tempRoot -and [IO.Path]::GetFileName($resolved) -match '^tokzip-shortcut-[0-9a-f]{32}$' -and [IO.Directory]::Exists($resolved)) {
        Remove-Item -LiteralPath $resolved -Recurse -Force
    }
}
