# Nodovi agent installer for Windows.
#
#   irm https://nodovi.com/install.ps1 | iex
#
# Downloads the latest release, verifies its SHA-256 checksum, installs to
# %LOCALAPPDATA%\Programs\Nodovi and adds it to your user PATH.
# Override the source with $env:NODOVI_DOWNLOAD_BASE.
#
# Also installs llama.cpp's llama-server (official ggml-org release build,
# checksum-verified) to %APPDATA%\nodovi\llama so the agent can run your
# models itself. Skipped when llama-server is already on PATH.
# $env:NODOVI_SKIP_LLAMA=1 skips it; $env:NODOVI_LLAMA_VARIANT = cpu|vulkan|cuda.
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
  # ---- llama.cpp ---------------------------------------------------------------
  $data = Join-Path $env:APPDATA 'nodovi'
  New-Item -ItemType Directory -Force -Path (Join-Path $data 'models') | Out-Null
  if ($env:NODOVI_SKIP_LLAMA -eq '1') {
  } elseif (Get-Command llama-server -ErrorAction SilentlyContinue) {
    Write-Host "Found llama-server on your PATH; the agent will use it."
  } else {
    try {
      $repo = 'https://github.com/ggml-org/llama.cpp'
      $tag = $env:NODOVI_LLAMA_TAG
      $rel = if ($tag) { Invoke-RestMethod "https://api.github.com/repos/ggml-org/llama.cpp/releases/tags/$tag" } else { Invoke-RestMethod 'https://api.github.com/repos/ggml-org/llama.cpp/releases/latest' }
      $tag = $rel.tag_name
      $variant = $env:NODOVI_LLAMA_VARIANT
      if (-not $variant) {
        if ((Get-Command nvidia-smi -ErrorAction SilentlyContinue) -and $arch -eq 'amd64') { $variant = 'cuda' } else { $variant = 'vulkan' }
      }
      $la = if ($arch -eq 'arm64') { 'arm64' } else { 'x64' }
      $files = switch ($variant) {
        'cuda' { @("llama-$tag-bin-win-cuda-12.4-x64.zip", 'cudart-llama-bin-win-cuda-12.4-x64.zip') }
        'cpu' { @("llama-$tag-bin-win-cpu-$la.zip") }
        default { @("llama-$tag-bin-win-vulkan-$la.zip") }
      }
      $ldir = Join-Path $tmp 'llama'
      New-Item -ItemType Directory -Force -Path $ldir | Out-Null
      foreach ($f in $files) {
        $asset = $rel.assets | Where-Object { $_.name -eq $f } | Select-Object -First 1
        if (-not $asset -or -not $asset.digest) { throw "No checksum published for $f" }
        Write-Host "Downloading llama.cpp $tag ($variant)..."
        $zip = Join-Path $tmp $f
        Invoke-WebRequest -UseBasicParsing -Uri "$repo/releases/download/$tag/$f" -OutFile $zip
        $want = ($asset.digest -replace '^sha256:', '').ToLower()
        $got = (Get-FileHash -Algorithm SHA256 $zip).Hash.ToLower()
        if ($want -ne $got) { throw "Checksum mismatch for $f" }
        Expand-Archive -Force -Path $zip -DestinationPath $ldir
      }
      if (-not (Get-ChildItem -Recurse -Path $ldir -Filter 'llama-server.exe' | Select-Object -First 1)) { throw "The download didn't contain llama-server.exe" }
      $dest = Join-Path $data 'llama'
      if (Test-Path $dest) { Remove-Item -Recurse -Force $dest }
      Copy-Item -Recurse -Force $ldir $dest
      Write-Host "Installed llama.cpp $tag to $dest"
    } catch {
      Write-Host "Skipped llama.cpp: $($_.Exception.Message). Install it yourself (https://github.com/ggml-org/llama.cpp) or run this installer again."
    }
  }

  Write-Host ""
  Write-Host "Next:"
  Write-Host "  nodovi models add <your-model.gguf>  serve a model (or put .gguf files in $data\models)"
  Write-Host "  nodovi up                            connect this machine (shows a code to approve)"
  Write-Host "  nodovi service install               run in the background (from an Administrator terminal)"
}
finally {
  Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
}
