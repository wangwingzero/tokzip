#Requires -Version 5.1
$ErrorActionPreference = 'Stop'
$generator = Join-Path $PSScriptRoot 'new-shortcut.ps1'
$root = Join-Path ([IO.Path]::GetTempPath()) ('tokzip-shortcut-' + [guid]::NewGuid().ToString('N'))
$dataDir = Join-Path $root '测试 🧪 Agent [1]'
$destination = Join-Path $root '17-加速监控台（常驻）.lnk'
$gui = Join-Path $dataDir 'Example Agent.exe'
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
    $folder = (New-Object -ComObject Shell.Application).NameSpace($root)
    $savedFile = $folder.ParseName([IO.Path]::GetFileName($destination))
    $link = $savedFile.GetLink
    $linkArguments = $savedFile.ExtendedProperty('System.Link.Arguments')
    Assert-Shortcut ($link.Path -eq (Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe')) 'Unexpected shell'
    Assert-Shortcut ($link.ShowCommand -eq 1) 'Existing monitor shortcuts must open normally'
    Assert-Shortcut ($link.WorkingDirectory -eq $dataDir) 'Wrong instance directory'
    $monitor = Join-Path $PSScriptRoot 'monitor.ps1'
    Assert-Shortcut ($linkArguments.Contains("-File `"$monitor`" -DataDir `"$dataDir`" -TargetExe `"$gui`"")) 'GUI arguments were not quoted correctly'
    Assert-Shortcut ($linkArguments -notmatch '-Command|-LegacyAgy|-OpenDashboard|-MonitorOnly') 'Extra options leaked into GUI shortcut'
    $original = (Get-FileHash -LiteralPath $destination).Hash
    Assert-Refused { & $generator @options -MonitorOnly }
    Assert-Shortcut ((Get-FileHash -LiteralPath $destination).Hash -eq $original) 'An existing shortcut was overwritten'
    $options.OutputPath = Join-Path $root 'cli.lnk'
    $null = & $generator @options -MonitorOnly
    Assert-Shortcut ($folder.ParseName('cli.lnk').ExtendedProperty('System.Link.Arguments').EndsWith(' -MonitorOnly')) 'Missing monitor-only flag'
    $options.OutputPath = Join-Path $root 'web.lnk'
    $null = & $generator @options -OpenDashboard
    Assert-Shortcut ($folder.ParseName('web.lnk').ExtendedProperty('System.Link.Arguments').EndsWith(' -OpenDashboard')) 'Missing dashboard flag'
    $options.OutputPath = Join-Path $root 'legacy.lnk'
    $null = & $generator @options -LegacyAgy
    Assert-Shortcut ($folder.ParseName('legacy.lnk').ExtendedProperty('System.Link.Arguments').EndsWith(' -LegacyAgy')) 'Legacy compatibility must be opt-in'
    $options.OutputPath = Join-Path $root 'invalid.lnk'
    Assert-Refused { & $generator @options -TargetExe $gui -OpenDashboard }
    Assert-Refused { & $generator @options -TargetExe $gui -MonitorOnly }
    Assert-Refused { & $generator @options -TargetExe (Join-Path $dataDir 'absent.exe') }
    Assert-Refused { & $generator @options -TargetExe (Join-Path $dataDir 'config.json') }
    Assert-Refused { & $generator -Name '..\other' -DataDir $dataDir -OutputPath $options.OutputPath }
    Assert-Refused { & $generator -Name 'test' -DataDir $root -OutputPath $options.OutputPath }
    Assert-Refused { & $generator -Name 'test' -DataDir $dataDir -OutputPath (Join-Path $root 'other.txt') }
    $hubFolder = Join-Path $root '统一入口 [1]'
    $null = [IO.Directory]::CreateDirectory($hubFolder)
    $hubConfig = Join-Path $hubFolder 'hub.json'
    [IO.File]::WriteAllText($hubConfig, '{}')
    Assert-Refused { & $generator @options -Background }
    Assert-Refused { & $generator @options -HubConfig $hubConfig -TargetExe $gui }
    Assert-Refused { & $generator @options -HubConfig $hubConfig -MonitorOnly }
    Assert-Refused { & $generator @options -HubConfig $hubConfig -OpenDashboard }
    Assert-Refused { & $generator @options -HubConfig $hubConfig -LegacyAgy }
    Assert-Refused { & $generator @options -HubConfig '' }
    Assert-Refused { & $generator @options -HubConfig (Join-Path $root 'missing.json') }
    Assert-Refused { & $generator @options -HubConfig $hubFolder }
    Assert-Refused { & $generator @options -HubConfig $gui }
    Assert-Refused { & $generator -Name 'Hub' -DataDir $hubFolder -HubConfig $hubConfig -OutputPath $options.OutputPath }
    Assert-Shortcut (-not [IO.File]::Exists($options.OutputPath)) 'An invalid request left a shortcut behind'
    Remove-Item -LiteralPath (Join-Path $dataDir 'tokzip-launch.exe')
    Assert-Refused { & $generator @options -TargetExe $gui }
    $options.OutputPath = Join-Path $root 'tracking.lnk'
    $null = & $generator @options -LegacyAgy
    Assert-Shortcut ([IO.File]::Exists($options.OutputPath)) 'A legacy transition must not require the optional GUI launcher'
    Remove-Item -LiteralPath (Join-Path $dataDir 'config.json')
    $options.OutputPath = Join-Path $root '统一监控台.lnk'
    $null = & $generator @options -HubConfig $hubConfig -WhatIf
    Assert-Shortcut (-not [IO.File]::Exists($options.OutputPath)) 'Hub WhatIf must not create a file'
    Push-Location -LiteralPath $root
    try {
        $result = & $generator @options -HubConfig '.\统一入口 [1]\hub.json'
    } finally {
        Pop-Location
    }
    Assert-Shortcut ($result.FullName -ceq $options.OutputPath) 'Expected a single Hub shortcut result'
    $hubFile = $folder.ParseName('统一监控台.lnk')
    $hubLink = $hubFile.GetLink
    Assert-Shortcut ($hubLink.Path -ceq (Join-Path $dataDir 'tokzip-client.exe')) 'Hub must target the client directly'
    Assert-Shortcut ($hubLink.WorkingDirectory -ceq $dataDir) 'Wrong Hub working directory'
    Assert-Shortcut ($hubLink.ShowCommand -eq 7) 'Hub must start minimized without focus'
    Assert-Shortcut ($hubFile.ExtendedProperty('System.Link.Arguments') -ceq "-hub `"$hubConfig`" -open") 'Unexpected Hub arguments'
    $original = (Get-FileHash -LiteralPath $options.OutputPath).Hash
    Assert-Refused { & $generator @options -HubConfig $hubConfig -Background }
    Assert-Shortcut ((Get-FileHash -LiteralPath $options.OutputPath).Hash -eq $original) 'An existing Hub shortcut was overwritten'
    $options.OutputPath = Join-Path $root '登录后台.lnk'
    $null = & $generator @options -HubConfig $hubConfig -Background
    $backgroundFile = $folder.ParseName('登录后台.lnk')
    Assert-Shortcut ($backgroundFile.GetLink.Path -ceq $hubLink.Path) 'Background Hub must use the same client'
    Assert-Shortcut ($backgroundFile.GetLink.ShowCommand -eq 7) 'Background Hub must start minimized without focus'
    Assert-Shortcut ($backgroundFile.ExtendedProperty('System.Link.Arguments') -ceq "-hub `"$hubConfig`"") 'Background Hub must not open the dashboard'
    Write-Output "PASS: $checks shortcut checks"
} finally {
    $tempRoot = [IO.Path]::GetFullPath([IO.Path]::GetTempPath()).TrimEnd('\')
    $resolved = [IO.Path]::GetFullPath($root)
    if ([IO.Path]::GetDirectoryName($resolved) -eq $tempRoot -and [IO.Path]::GetFileName($resolved) -match '^tokzip-shortcut-[0-9a-f]{32}$' -and [IO.Directory]::Exists($resolved)) {
        Remove-Item -LiteralPath $resolved -Recurse -Force
    }
}
