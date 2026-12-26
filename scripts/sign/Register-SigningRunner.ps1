# Register-SigningRunner.ps1
#
# Makes the GitHub Actions runner on the signing computer start by itself when
# you sign in to Windows. Run it once, as the user who enters the YubiKey PIN,
# after the runner is configured (WINDOWS_CODE_SIGNING.md, step 4):
#
#   pwsh .\scripts\sign\Register-SigningRunner.ps1 -RunnerDir C:\actions-runner
#
# It registers a scheduled task, NOT a Windows service. A service runs in
# session 0, where the YubiKey PIN dialog cannot be seen, and signing hangs.
# The task runs run.cmd in your own desktop session. The cost: after a reboot
# the runner stays offline until you sign in.
#
# Safe to run again: it replaces its own task.

[CmdletBinding()]
param(
    # The folder the runner was configured in (it holds run.cmd).
    [Parameter(Mandatory = $true, Position = 0)]
    [string]$RunnerDir,

    [string]$TaskName = "AIExpedite signing runner"
)

$ErrorActionPreference = "Stop"

$RunnerDir = (Resolve-Path -LiteralPath $RunnerDir).ProviderPath.TrimEnd('\')
$runCmd = Join-Path $RunnerDir "run.cmd"
if (-not (Test-Path -LiteralPath $runCmd)) {
    throw "run.cmd not found in $RunnerDir. Pass the folder the runner was installed in."
}
if (-not (Test-Path -LiteralPath (Join-Path $RunnerDir ".runner"))) {
    throw "The runner in $RunnerDir is not configured yet. Run config.cmd first (WINDOWS_CODE_SIGNING.md, step 4)."
}

# A runner installed as a service would hold the registration and sign from
# session 0. Only a service that runs from this folder is in the way.
$service = Get-CimInstance Win32_Service -Filter "Name LIKE 'actions.runner.%'" |
    Where-Object { $_.PathName -and $_.PathName.Trim('"').StartsWith("$RunnerDir\", [StringComparison]::OrdinalIgnoreCase) } |
    Select-Object -First 1
if ($service) {
    throw @"
The runner in $RunnerDir is installed as the Windows service '$($service.Name)'.
A service cannot show the YubiKey PIN dialog. Uninstall it from an elevated PowerShell 7, then run this script again:
  Stop-Service '$($service.Name)'
  Remove-Service '$($service.Name)'
"@
}

$user = [Security.Principal.WindowsIdentity]::GetCurrent().Name

$action = New-ScheduledTaskAction -Execute "$env:SystemRoot\System32\cmd.exe" `
    -Argument "/c `"`"$runCmd`"`"" -WorkingDirectory $RunnerDir

# At sign-in, then every 5 minutes: IgnoreNew below drops the repeat while the
# runner is running, so a repeat only brings back one that stopped.
# New-ScheduledTaskTrigger cannot repeat an -AtLogOn trigger itself.
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
$trigger.Repetition = (New-ScheduledTaskTrigger -Once -At (Get-Date) `
        -RepetitionInterval (New-TimeSpan -Minutes 5)).Repetition

# The defaults would stop the runner after 72 hours or on battery, and run its
# builds below normal priority (7).
$settings = New-ScheduledTaskSettingsSet -MultipleInstances IgnoreNew `
    -ExecutionTimeLimit ([TimeSpan]::Zero) `
    -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -Priority 5

# Interactive: the task runs only while this user is signed in, on their desktop.
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited

try {
    Register-ScheduledTask -TaskName $TaskName -Force `
        -Description "Starts the GitHub Actions runner that signs Windows releases. See WINDOWS_CODE_SIGNING.md." `
        -Action $action -Trigger $trigger -Settings $settings -Principal $principal | Out-Null
} catch {
    throw "The task could not be registered: $($_.Exception.Message) If access was denied, run this script from an elevated PowerShell of the same user ($user)."
}

Write-Host "Registered the task '$TaskName' for $user." -ForegroundColor Green
Write-Host ""
Write-Host "NEXT STEPS:" -ForegroundColor Cyan
Write-Host "  1. Close any runner window you started by hand, then sign out of Windows and in again."
Write-Host "  2. A runner window opens. Leave it open."
Write-Host "  3. Check that the runner is 'Idle':"
Write-Host "     https://github.com/AIExpedite/aiexpedite-local-terminal/settings/actions/runners"
