# Build the Windows GUI (wails3 + Vue).
# wails3 v3 on Windows is pure Go: CGO_ENABLED=0, no mingw-w64 gcc needed.
# The real entry is main.go (//go:build windows); stub.go is only for non-Windows.
# NOTE: keep this script ASCII-only. Windows PowerShell 5.1 decodes BOM-less
# UTF-8 .ps1 files as ANSI, which corrupts non-ASCII text and breaks parsing.
$ErrorActionPreference = "Stop"
Set-Location (Join-Path $PSScriptRoot "..")

# ---- 1. Version (injected into internal/bridge.Version) ----
$version = "dev"
try { $version = (git describe --tags --always 2>$null).Trim() }
catch { }
if (-not $version) { $version = "dev" }

# ---- 2. Build the Vue frontend ----
Write-Host "==> Building Vue frontend"
Push-Location frontend
if (-not (Test-Path node_modules)) {
    npm install
}
npm run build
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
Pop-Location

# ---- 3. Copy the frontend output into the Go embed directory ----
$assets = "cmd/db-fly-gui/assets"
Remove-Item -Recurse -Force $assets -ErrorAction SilentlyContinue
New-Item -ItemType Directory -Force -Path $assets | Out-Null
Copy-Item -Recurse -Force frontend/dist/* $assets/
Write-Host "==> Frontend assets copied to $assets"

# ---- 4. Application icon, derived from the repository-root logo.png ----
# logo.png is the single source of truth. This step refreshes:
#   cmd/db-fly-gui/icon.png             -> //go:embed, Options.Icon (Linux/macOS)
#   build/windows/icon.ico             -> multi-size Windows icon (exe + NSIS installer)
#   build/darwin/icon.icns             -> macOS bundle icon (used by build/gui.sh)
#   cmd/db-fly-gui/rsrc_windows_*.syso -> linked into the .exe (Explorer/taskbar icon)
$wails = Get-Command wails3 -ErrorAction SilentlyContinue
if (-not $wails) {
    throw "wails3 CLI not found. Install it with: go install github.com/wailsapp/wails/v3/cmd/wails3@v3.0.0"
}

$guiDir = "cmd/db-fly-gui"
$iconDir = "build/windows"
$iconFile = Join-Path $iconDir "icon.ico"
$arch = (go env GOARCH).Trim()
$syso = Join-Path $guiDir "rsrc_windows_$arch.syso"

Copy-Item -Force logo.png (Join-Path $guiDir "icon.png")
New-Item -ItemType Directory -Force -Path $iconDir | Out-Null

# The same logo also feeds the macOS bundle icon used by build/gui.sh.
New-Item -ItemType Directory -Force -Path "build/darwin" | Out-Null
wails3 generate icons -input logo.png -windowsfilename $iconFile -macfilename "build/darwin/icon.icns"
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

# generate syso is pure Go (winres): no windres / gcc needed for this step.
# It embeds the .ico, the app manifest and version info as PE resources.
wails3 generate syso -icon $iconFile `
    -manifest (Join-Path $iconDir "wails.exe.manifest") `
    -info (Join-Path $iconDir "info.json") `
    -arch $arch -out $syso
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
Write-Host "==> Windows icon resource: $syso"

# ---- 5. Go build (pure Go; wails3 v3 needs no CGO on Windows) ----
# Optional slim build: set DB_FLY_TAGS="custom_providers db_mysql db_sqlite" to
# link only the selected database drivers. See internal/provider/all/all.go.
$env:CGO_ENABLED = "0"
$env:GOOS = "windows"
$tags = $env:DB_FLY_TAGS
$tagArgs = @()
if ($tags) { $tagArgs = @("-tags", $tags) }

New-Item -ItemType Directory -Force -Path dist | Out-Null
go build -trimpath @tagArgs `
  -ldflags "-s -w -buildid= -H windowsgui -X github.com/xywendz/db-fly/internal/bridge.Version=$version" `
  -o dist/db-fly-gui.exe ./cmd/db-fly-gui
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

# ---- 6. Guard against producing a silent stub ----
# The real entry imports wails3; the non-Windows stub does not. `go version -m`
# therefore proves the GUI (not the stub) was linked into the binary.
$bin = (Resolve-Path .\dist\db-fly-gui.exe).Path
$buildInfo = (go version -m $bin) -join "`n"
if ($buildInfo -notmatch "github.com/wailsapp/wails/v3") {
    Remove-Item -Force $bin
    throw "The binary does not contain the wails3 GUI entry (stub built by mistake). Check the build tags in cmd/db-fly-gui."
}

# ---- 7. Optional UPX compression ----
# If upx is on PATH, compress the exe to roughly one third of its size.
# Set DB_FLY_NO_UPX=1 to skip. A failed compression keeps the uncompressed exe.
if ($env:DB_FLY_NO_UPX -ne '1') {
    $upx = Get-Command upx -ErrorAction SilentlyContinue
    if ($upx) {
        $before = (Get-Item $bin).Length
        & upx --best $bin
        if ($LASTEXITCODE -eq 0 -and (Test-Path $bin)) {
            $after = (Get-Item $bin).Length
            Write-Host ("==> UPX: {0:N1} MB -> {1:N1} MB" -f ($before / 1MB), ($after / 1MB))
        } else {
            Write-Host "==> UPX failed; keeping the uncompressed exe"
        }
    }
}

$sizeMB = [math]::Round((Get-Item $bin).Length / 1MB, 1)
Write-Host "Built dist/db-fly-gui.exe ($sizeMB MB, pure Go / CGO_ENABLED=0, version $version, icon from logo.png)"
if ($tags) { Write-Host "Linked database providers: $tags" } else { Write-Host "Linked database providers: all (set DB_FLY_TAGS for a slim build)" }

# ---- 8. Optional Windows installer (NSIS) ----
# The zip published by CI is what the Wails updater consumes; the installer is
# for first-time setup. Set DB_FLY_NO_INSTALLER=1 to skip locally.
if ($env:DB_FLY_NO_INSTALLER -ne '1') {
    if (Get-Command makensis -ErrorAction SilentlyContinue) {
        Write-Host "==> Building Windows installer (NSIS)"
        & (Join-Path $PSScriptRoot "installer.ps1")
    }
    else {
        Write-Host "==> makensis not found; skipping installer (CI installs NSIS). Set DB_FLY_NO_INSTALLER=1 to silence."
    }
}
