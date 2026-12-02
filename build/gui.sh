#!/usr/bin/env bash
# Build the macOS GUI bundle (.app + .dmg) from the repository-root logo.png.
# Requires macOS with Xcode Command Line Tools, Node 20+, Go 1.26+ and wails3:
#   go install github.com/wailsapp/wails/v3/cmd/wails3@v3.0.0
set -euo pipefail
cd "$(dirname "$0")/.."

# ---- 1. Version (same source as build/gui.ps1 / build/installer.ps1) ----
version="dev"
if command -v git >/dev/null 2>&1; then
  version=$(git describe --tags --always 2>/dev/null || true)
fi
if [ -z "$version" ]; then version="dev"; fi

# Info.plist needs numeric marketing/version strings (v1.2.3-4-gdead -> 1.2.3).
short_version=$(printf '%s' "$version" | sed -E 's/^v//; s/^([0-9]+(\.[0-9]+){0,2}).*$/\1/')
case "$short_version" in
  '' | *[!0-9.]*) short_version="0.0.0" ;;
esac

# ---- 2. Build the Vue frontend and embed it into the Go binary ----
echo "==> Building Vue frontend"
if [ ! -d frontend/node_modules ]; then
  (cd frontend && npm install)
fi
(cd frontend && npm run build)

assets="cmd/db-fly-gui/assets"
rm -rf "$assets"
mkdir -p "$assets"
cp -R frontend/dist/. "$assets/"

# ---- 3. Application icon: logo.png -> icns for the macOS bundle ----
echo "==> Generating macOS icon from logo.png"
mkdir -p build/darwin
wails3 generate icons -input logo.png -macfilename build/darwin/icon.icns

# ---- 4. Go build (wails3 darwin backend uses the platform toolchain / CGO) ----
case "$(uname -m)" in
  arm64) arch="arm64" ;;
  *) arch="amd64" ;;
esac

echo "==> Building Go binary (darwin/$arch, version $version)"
export CGO_ENABLED=1
export GOOS=darwin
export GOARCH="$arch"
mkdir -p dist
go build -trimpath -tags production \
  -ldflags "-s -w -X github.com/xywendz/db-fly/internal/bridge.Version=$version" \
  -o "dist/db-fly-gui-darwin-$arch" ./cmd/db-fly-gui

# ---- 5. Assemble db-fly.app (Info.plist + icns from logo.png) ----
app="dist/db-fly.app"
rm -rf "$app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
cp "dist/db-fly-gui-darwin-$arch" "$app/Contents/MacOS/db-fly"
chmod +x "$app/Contents/MacOS/db-fly"
cp build/darwin/icon.icns "$app/Contents/Resources/db-fly.icns"
sed -e "s/__APP_VERSION__/$version/" -e "s/__APP_SHORT_VERSION__/$short_version/" \
  build/darwin/Info.plist > "$app/Contents/Info.plist"

# Ad-hoc signature keeps Gatekeeper from rejecting an unsigned bundle outright.
if command -v codesign >/dev/null 2>&1; then
  codesign --force --deep --sign - "$app"
fi

# ---- 6. Distributable .dmg installer ----
dmg="dist/db-fly-gui-darwin-$arch.dmg"
rm -f "$dmg"
hdiutil create -volname "db-fly" -srcfolder "$app" -ov -format UDZO "$dmg"
echo "==> Built $dmg (version $version, icon from logo.png)"
