# Nodovi agent installer for Windows.
#
#   irm https://nodovi.com/install.ps1 | iex
#
# Downloads the latest release, verifies its SHA-256 checksum, installs to
# %LOCALAPPDATA%\Programs\Nodovi and adds it to your user PATH.
# Override the source with $env:NODOVI_DOWNLOAD_BASE.
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

$base = if ($env:NODOVI_DOWNLOAD_BASE) { $env:NODOVI_DOWNLOAD_BASE } else { 'https://github.com/stark-shark/nodovi-agent/releases/latest/download' }
$arch = switch ($env:PROCESSOR_ARCHITECTURE) {
  'AMD64' { 'amd64' }
  'ARM64' { 'arm64' }
  default { throw "Unsupported CPU: $($env:PROCESSOR_ARCHITECTURE)" }
}
$name = "nodovi_windows_$arch.zip"
$tmp = Join-Path ([IO.Path]::GetTempPath()) ("nodovi-" + [Guid]::NewGuid())
New-Item -ItemType Directory -Path $tmp | Out-Null

try {
  Write-Host "Downloading Nodovi agent for windows/$arch..."
  Invoke-WebRequest -UseBasicParsing -Uri "$base/$name" -OutFile (Join-Path $tmp $name)
  Invoke-WebRequest -UseBasicParsing -Uri "$base/checksums.txt" -OutFile (Join-Path $tmp 'checksums.txt')

  $line = Get-Content (Join-Path $tmp 'checksums.txt') | Where-Object { $_ -match "\s$([regex]::Escape($name))$" } | Select-Object -First 1
  if (-not $line) { throw "No checksum listed for $name" }
  $want = ($line -split '\s+')[0].ToLower()
  $got = (Get-FileHash -Algorithm SHA256 (Join-Path $tmp $name)).Hash.ToLower()
  if ($want -ne $got) { throw "Checksum mismatch for $name (expected $want, got $got). Not installing." }

  $dir = Join-Path $env:LOCALAPPDATA 'Programs\Nodovi'
  New-Item -ItemType Directory -Force -Path $dir | Out-Null
  Expand-Archive -Force -Path (Join-Path $tmp $name) -DestinationPath $tmp
  Copy-Item -Force (Join-Path $tmp 'nodovi.exe') (Join-Path $dir 'nodovi.exe')

  $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
  if (($userPath -split ';') -notcontains $dir) {
    [Environment]::SetEnvironmentVariable('Path', ($userPath.TrimEnd(';') + ";$dir"), 'User')
    $env:Path += ";$dir"
    Write-Host "Added $dir to your PATH (open a new terminal to use it everywhere)."
  }

  Write-Host ""
  Write-Host "Installed $(& (Join-Path $dir 'nodovi.exe') version) to $dir"
  Write-Host ""
  Write-Host "Next:"
  Write-Host "  nodovi up                  connect this machine (shows a code to approve)"
  Write-Host "  nodovi service install     run in the background (from an Administrator terminal)"
}
finally {
  Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
}
