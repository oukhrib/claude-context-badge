#!/usr/bin/env bash
# Builds the macOS app and the command-line binary (both universal: Apple silicon + Intel). Needs Xcode and Go.
#   dist/Context Badge.app    the menu bar app
#   dist/ContextBadge.zip     what users download
#   dist/ctx-badge            the same program, for the command-line installer
#   dist/ctx-badge-linux-*    Linux (x86_64, arm64): run it once; it adds a tray icon and starts at login
#   dist/ContextBadge-windows-*.exe   Windows (x64, ARM64): the same, from wherever the .exe is
#   dist/update.p7            what "Update Automatically" reads (signed builds only): upload it with the rest
#
# Signing: ad-hoc by default (fine for your own Mac; downloaded copies need "Open Anyway" in
# System Settings → Privacy & Security). For a download that opens normally, sign and notarize:
#   VERSION=1.2.3 CODESIGN_ID="Developer ID Application: Your Name (TEAMID)" NOTARY_PROFILE=your-notarytool-profile ./build.sh
set -euo pipefail
cd "$(dirname "$0")"

VERSION="${VERSION:-1.0.0}"
APP="dist/Context Badge.app"
export DEVELOPER_DIR="${DEVELOPER_DIR:-$(xcode-select -p)}"
[[ "$DEVELOPER_DIR" == *Xcode*.app* ]] || DEVELOPER_DIR=$(ls -d /Applications/Xcode*.app/Contents/Developer 2>/dev/null | head -1)
[ -n "$DEVELOPER_DIR" ] || { echo "Xcode is required"; exit 1; }
export SDKROOT="$(xcrun --sdk macosx --show-sdk-path)" MACOSX_DEPLOYMENT_TARGET=13.0 CGO_ENABLED=1
CLANG="$(xcrun -f clang)"

rm -rf dist && mkdir -p dist
for arch in arm64 amd64; do
  carch=$([ $arch = amd64 ] && echo x86_64 || echo arm64)
  CC="$CLANG -arch $carch" GOOS=darwin GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "dist/bin-$arch" .
done

mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
lipo -create -output "$APP/Contents/MacOS/ContextBadge" dist/bin-arm64 dist/bin-amd64
rm dist/bin-arm64 dist/bin-amd64

# icon
ICONSET=dist/AppIcon.iconset; mkdir -p $ICONSET
[ -f assets/icon-1024.png ] || swift assets/icon.swift assets/icon-1024.png
for s in 16 32 128 256 512; do
  sips -z $s $s assets/icon-1024.png --out $ICONSET/icon_${s}x${s}.png >/dev/null
  sips -z $((s*2)) $((s*2)) assets/icon-1024.png --out $ICONSET/icon_${s}x${s}@2x.png >/dev/null
done
iconutil -c icns $ICONSET -o "$APP/Contents/Resources/AppIcon.icns"; rm -rf $ICONSET

cat > "$APP/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleName</key><string>Context Badge</string>
  <key>CFBundleDisplayName</key><string>Context Badge</string>
  <key>CFBundleIdentifier</key><string>dev.ctxbadge.ContextBadge</string>
  <key>CFBundleExecutable</key><string>ContextBadge</string>
  <key>CFBundleIconFile</key><string>AppIcon</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>$VERSION</string>
  <key>CFBundleVersion</key><string>$VERSION</string>
  <key>LSMinimumSystemVersion</key><string>13.0</string>
  <key>LSUIElement</key><true/>
  <key>NSAppTransportSecurity</key><dict><key>NSAllowsLocalNetworking</key><true/></dict>
  <key>LSApplicationCategoryType</key><string>public.app-category.developer-tools</string>
  <key>NSHumanReadableCopyright</key><string>MIT License. Unofficial; not made by Anthropic.</string>
</dict></plist>
PLIST

if [ -n "${CODESIGN_ID:-}" ]; then
  codesign --force --options runtime --timestamp --sign "$CODESIGN_ID" "$APP"
else
  codesign --force --sign - "$APP"
fi
codesign --verify --strict "$APP"
# The command-line copy needs its own signature: the app's one refers to the bundle's Info.plist,
# and macOS kills a binary whose signature doesn't match.
cp "$APP/Contents/MacOS/ContextBadge" dist/ctx-badge
if [ -n "${CODESIGN_ID:-}" ]; then
  codesign --force --options runtime --timestamp --identifier local.claude-ctx-badge.cli --sign "$CODESIGN_ID" dist/ctx-badge
else
  codesign --force --identifier local.claude-ctx-badge.cli --sign - dist/ctx-badge
fi
codesign --verify --strict dist/ctx-badge
ditto -c -k --keepParent "$APP" dist/ContextBadge.zip

if [ -n "${NOTARY_PROFILE:-}" ]; then
  xcrun notarytool submit dist/ContextBadge.zip --keychain-profile "$NOTARY_PROFILE" --wait
  xcrun stapler staple "$APP"
  rm dist/ContextBadge.zip && ditto -c -k --keepParent "$APP" dist/ContextBadge.zip
fi
# Linux (x86_64 + arm64): one static binary each, no cgo
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "dist/ctx-badge-linux-$arch" .
done
echo "built dist/ctx-badge-linux-amd64, dist/ctx-badge-linux-arm64"
# Windows (x64 + ARM64): one portable .exe each, no cgo, built as a GUI program (no console window)
for arch in amd64 arm64; do
  name=$([ $arch = amd64 ] && echo x64 || echo arm64)
  CGO_ENABLED=0 GOOS=windows GOARCH=$arch go build -trimpath -ldflags "-s -w -H=windowsgui -X main.version=$VERSION" -o "dist/ContextBadge-windows-$name.exe" .
done
echo "built dist/ContextBadge-windows-x64.exe, dist/ContextBadge-windows-arm64.exe"
# What "Update Automatically" reads: the version and each download's SHA-256, signed with the Developer ID
# certificate (update.go accepts no other). Without CODESIGN_ID there is none, and nobody updates to the build.
if [ -n "${CODESIGN_ID:-}" ]; then
  python3 - "$VERSION" > dist/update.json <<'PY'
import hashlib, json, os, sys
names = ["ContextBadge.zip", "ctx-badge-linux-amd64", "ctx-badge-linux-arm64",
         "ContextBadge-windows-x64.exe", "ContextBadge-windows-arm64.exe"]
files = {}
for n in names:
    data = open(os.path.join("dist", n), "rb").read()
    files[n] = {"sha256": hashlib.sha256(data).hexdigest(), "size": len(data)}
print(json.dumps({"version": sys.argv[1], "files": files}, indent=1))
PY
  security cms -S -H SHA256 -N "$CODESIGN_ID" -i dist/update.json -o dist/update.p7
  rm dist/update.json
  echo "built dist/update.p7"
fi
echo "built $APP ($(lipo -archs "$APP/Contents/MacOS/ContextBadge")), dist/ContextBadge.zip ($(du -h dist/ContextBadge.zip | cut -f1))"
