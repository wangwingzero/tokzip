#Requires -Version 5.1
[CmdletBinding(SupportsShouldProcess)]
param(
    [Parameter(Mandatory)][string]$Name,
    [string]$DataDir = (Join-Path $env:LOCALAPPDATA 'tokzip'),
    [string]$OutputPath,
    [string]$TargetExe,
    [switch]$MonitorOnly,
    [switch]$OpenDashboard,
    [switch]$LegacyAgy
)

$ErrorActionPreference = 'Stop'
$Name = $Name.Trim()
if (-not $Name -or $Name.IndexOfAny([IO.Path]::GetInvalidFileNameChars()) -ge 0) {
    throw 'Name must be a display name, not a path.'
}
if (($TargetExe -and ($MonitorOnly -or $OpenDashboard)) -or ($MonitorOnly -and $OpenDashboard)) {
    throw 'Select only one of -TargetExe, -MonitorOnly or -OpenDashboard.'
}
$DataDir = (Get-Item -LiteralPath $DataDir -Force).FullName
if ($DataDir -notmatch '^[A-Za-z]:\\.+' -or -not [IO.Directory]::Exists($DataDir)) {
    throw 'DataDir must be a local instance directory.'
}
$monitor = Join-Path $PSScriptRoot 'monitor.ps1'
$powershell = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
$required = @($monitor, $powershell, (Join-Path $DataDir 'tokzip-client.exe'), (Join-Path $DataDir 'config.json'))
if (-not $MonitorOnly -and -not $OpenDashboard) { $required += Join-Path $DataDir 'tokzip-launch.exe' }
foreach ($file in $required) {
    if (-not [IO.File]::Exists($file)) { throw "Missing required file: $file" }
}
$arguments = '-NoLogo -NoProfile -ExecutionPolicy Bypass -File "{0}" -DataDir "{1}"' -f $monitor, $DataDir
if ($TargetExe) {
    $TargetExe = (Get-Item -LiteralPath $TargetExe -Force).FullName
    if (-not [IO.File]::Exists($TargetExe) -or [IO.Path]::GetExtension($TargetExe) -ne '.exe') {
        throw 'TargetExe must be a desktop executable (.exe). Use -MonitorOnly for CLI tools.'
    }
    $arguments += ' -TargetExe "{0}"' -f $TargetExe
}
if ($MonitorOnly) { $arguments += ' -MonitorOnly' }
if ($OpenDashboard) { $arguments += ' -OpenDashboard' }
if ($LegacyAgy) { $arguments += ' -LegacyAgy' }
if (-not $OutputPath) {
    $OutputPath = Join-Path ([Environment]::GetFolderPath('DesktopDirectory')) "$Name - TokZip 加速监控台.lnk"
}
$OutputPath = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutputPath)
$folder = [IO.Path]::GetDirectoryName($OutputPath)
if ([IO.Path]::GetExtension($OutputPath) -ne '.lnk' -or -not [IO.Directory]::Exists($folder)) {
    throw 'OutputPath must be a .lnk in an existing directory.'
}
if (Test-Path -LiteralPath $OutputPath) { throw "Refusing to overwrite: $OutputPath" }
if (-not $PSCmdlet.ShouldProcess($OutputPath, 'Create TokZip shortcut')) { return }
$temporary = Join-Path $folder ('.tokzip-' + [guid]::NewGuid().ToString('N') + '.lnk')
try {
    $shell = New-Object -ComObject WScript.Shell
    $link = $shell.CreateShortcut($temporary)
    $link.TargetPath = $powershell
    $link.Arguments = $arguments
    $link.WorkingDirectory = $DataDir
    $link.Description = "TokZip · $Name"
    $link.WindowStyle = 1
    $link.Save()
    $saved = $shell.CreateShortcut($temporary)
    if ($saved.TargetPath -ne $powershell -or $saved.Arguments -cne $arguments -or $saved.WorkingDirectory -ne $DataDir) {
        throw 'Shortcut verification failed. Check the installation path and its length.'
    }
    [IO.File]::Move($temporary, $OutputPath)
    Get-Item -LiteralPath $OutputPath
} finally {
    if ([IO.File]::Exists($temporary)) { Remove-Item -LiteralPath $temporary -Force }
}
