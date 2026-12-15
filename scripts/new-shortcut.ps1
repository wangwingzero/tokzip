#Requires -Version 5.1
[CmdletBinding(SupportsShouldProcess)]
param(
    [Parameter(Mandatory)][string]$Name,
    [string]$DataDir = (Join-Path $env:LOCALAPPDATA 'tokzip'),
    [string]$OutputPath,
    [string]$TargetExe,
    [switch]$MonitorOnly,
    [switch]$OpenDashboard,
    [switch]$LegacyAgy,
    [ValidateNotNullOrEmpty()][string]$HubConfig,
    [switch]$Background
)

$ErrorActionPreference = 'Stop'
$Name = $Name.Trim()
if (-not $Name -or $Name.IndexOfAny([IO.Path]::GetInvalidFileNameChars()) -ge 0) {
    throw 'Name must be a display name, not a path.'
}
if (($TargetExe -and ($MonitorOnly -or $OpenDashboard)) -or ($MonitorOnly -and $OpenDashboard)) {
    throw 'Select only one of -TargetExe, -MonitorOnly or -OpenDashboard.'
}
if ($HubConfig -and ($PSBoundParameters.ContainsKey('TargetExe') -or $MonitorOnly -or $OpenDashboard -or $LegacyAgy)) {
    throw 'HubConfig cannot be combined with -TargetExe, -MonitorOnly, -OpenDashboard or -LegacyAgy.'
}
if ($Background -and -not $HubConfig) { throw 'Background requires -HubConfig.' }
$DataDir = (Get-Item -LiteralPath $DataDir -Force).FullName
if ($DataDir -notmatch '^[A-Za-z]:\\.+' -or -not [IO.Directory]::Exists($DataDir)) {
    throw 'DataDir must be a local instance directory.'
}
$client = Join-Path $DataDir 'tokzip-client.exe'
if ($HubConfig) {
    $HubConfig = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($HubConfig)
    if ($HubConfig -notmatch '^[A-Za-z]:\\' -or [IO.Path]::GetExtension($HubConfig) -ne '.json') {
        throw 'HubConfig must be a local JSON file.'
    }
    $required = @($client, $HubConfig)
    $shortcutTarget = $client
    $windowStyle = 7
    $arguments = '-hub "{0}"' -f $HubConfig
    if (-not $Background) { $arguments += ' -open' }
} else {
    $monitor = Join-Path $PSScriptRoot 'monitor.ps1'
    $shortcutTarget = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
    $windowStyle = 1
    $required = @($monitor, $shortcutTarget, $client, (Join-Path $DataDir 'config.json'))
    if ($TargetExe -or (-not $MonitorOnly -and -not $OpenDashboard -and -not $LegacyAgy)) {
        $required += Join-Path $DataDir 'tokzip-launch.exe'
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
}
foreach ($file in $required) {
    if (-not [IO.File]::Exists($file)) { throw "Missing required file: $file" }
}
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
    $link.WindowStyle = $windowStyle
    $link.Save()
    $directory = (New-Object -ComObject Shell.Application).NameSpace($folder)
    $fileName = [IO.Path]::GetFileName($temporary)
    $native = $directory.ParseName($fileName).GetLink
    $native.Path = $shortcutTarget
    $native.WorkingDirectory = $DataDir
    $native.Arguments = $arguments
    $native.Description = "TokZip · $Name"
    $native.Save()
    $savedFile = $directory.ParseName($fileName)
    $saved = $savedFile.GetLink
    if ($saved.Path -ne $shortcutTarget) { throw 'Shortcut target verification failed.' }
    if ($saved.ShowCommand -ne $windowStyle) { throw 'Shortcut window style verification failed.' }
    if ($saved.WorkingDirectory -ne $DataDir) { throw 'Shortcut working directory verification failed.' }
    $savedArguments = [string]$savedFile.ExtendedProperty('System.Link.Arguments')
    if ($savedArguments -cne $arguments) { throw "Shortcut argument mismatch: expected $($arguments.Length) characters, read $($savedArguments.Length)." }
    [IO.File]::Move($temporary, $OutputPath)
    Get-Item -LiteralPath $OutputPath
} finally {
    if ([IO.File]::Exists($temporary)) { Remove-Item -LiteralPath $temporary -Force }
}
