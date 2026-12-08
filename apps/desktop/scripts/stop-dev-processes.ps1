param(
    [Parameter(Mandatory = $true)] [string] $DesktopRoot,
    [Parameter(Mandatory = $true)] [int] $Port
)

$ErrorActionPreference = 'Stop'

function Test-NodeScript($Process, [string] $ScriptPath) {
    if (!$Process -or $Process.Name -ne 'node.exe' -or !$Process.CommandLine) { return $false }
    $argument = [regex]::Match($Process.CommandLine, '^(?:"[^"]+"|\S+)\s+(?:"([^"]+)"|(\S+))')
    if (!$argument.Success) { return $false }
    $path = ($argument.Groups[1].Value + $argument.Groups[2].Value).Replace('/', '\')
    $expected = $ScriptPath.Replace('/', '\')
    if (![IO.Path]::IsPathRooted($expected)) { return $path -eq $expected }
    if ($path -notmatch '^(?:[a-z]:\\|\\\\)') { return $false }
    try {
        return [IO.Path]::GetFullPath($path) -eq [IO.Path]::GetFullPath($expected)
    } catch {
        return $false
    }
}

function Test-DesktopVite($Process) {
    if (Test-NodeScript $Process $vitePath) { return $true }

    # Previous launchers used a relative Vite path. Require a live Tauri parent
    # from this checkout before treating one of those listeners as ours.
    if (!(Test-NodeScript $Process '../web/node_modules/vite/bin/vite.js')) { return $false }
    for ($depth = 0; $depth -lt 4 -and $Process.ParentProcessId; $depth++) {
        $parent = Get-CimInstance Win32_Process -Filter "ProcessId = $($Process.ParentProcessId)"
        if (!$parent -or $parent.CreationDate -gt $Process.CreationDate) { return $false }
        if (Test-NodeScript $parent $tauriPath) { return $true }
        $Process = $parent
    }
    return $false
}

function Stop-DevProcess([System.Diagnostics.Process] $Process) {
    $id = $Process.Id
    $name = $Process.ProcessName
    try {
        $Process.Kill()
    } catch {
        if (!$Process.HasExited) { throw }
    }
    if (!$Process.WaitForExit(5000)) { throw "Timed out stopping $name (PID $id)." }
    Write-Host "Stopped $name (PID $id)."
}

function Test-IPv4PortAvailable {
    $listener = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, $Port)
    try {
        $listener.Start()
        return $true
    } catch [Net.Sockets.SocketException] {
        if ($_.Exception.GetBaseException().SocketErrorCode -in @('AddressAlreadyInUse', 'AccessDenied')) { return $false }
        throw
    } finally {
        $listener.Stop()
    }
}

$vitePath = [IO.Path]::GetFullPath((Join-Path $DesktopRoot '../web/node_modules/vite/bin/vite.js'))
$tauriPath = Join-Path $DesktopRoot 'node_modules/@tauri-apps/cli/tauri.js'
$portListeners = Get-NetTCPConnection -State Listen | Where-Object { $_.LocalPort -eq $Port }
$conflictingListeners = $portListeners |
    Where-Object { $_.LocalAddress -in @('127.0.0.1', '0.0.0.0', '::ffff:127.0.0.1', '::ffff:0.0.0.0') }
# Windows reports both IPv6-only and dual-stack wildcard listeners as ::.
if (!$conflictingListeners -and !(Test-IPv4PortAvailable)) {
    $conflictingListeners = $portListeners | Where-Object { $_.LocalAddress -eq '::' }
}
$listenerIds = $conflictingListeners | Select-Object -ExpandProperty OwningProcess -Unique
$previousVite = foreach ($processId in $listenerIds) {
    $entry = Get-CimInstance Win32_Process -Filter "ProcessId = $processId"
    if (!$entry) { continue }
    if (!(Test-DesktopVite $entry)) {
        throw "Port $Port is in use by PID $processId. Close the listener before starting Milevia."
    }
    $process = Get-Process -Id $processId -ErrorAction SilentlyContinue
    if (!$process -or $process.HasExited) { continue }
    if ([Math]::Abs(($process.StartTime - $entry.CreationDate).TotalMilliseconds) -gt 1) {
        throw "Port $Port changed owners during cleanup. Retry starting Milevia."
    }
    $process
}
foreach ($process in $previousVite) { Stop-DevProcess $process }
if (!(Test-IPv4PortAvailable)) { throw "Milevia cannot bind to 127.0.0.1:$Port. Check whether the port is in use or reserved." }

foreach ($relativePath in @('src-tauri/target/debug/milevia-desktop.exe', 'binaries/milevia-control.exe')) {
    $binary = [IO.Path]::GetFullPath((Join-Path $DesktopRoot $relativePath))
    $name = [IO.Path]::GetFileNameWithoutExtension($binary)
    foreach ($process in Get-Process -Name $name -ErrorAction SilentlyContinue) {
        $path = $process.Path
        if ($path -and [IO.Path]::GetFullPath($path) -eq $binary) { Stop-DevProcess $process }
    }
}
exit 0
