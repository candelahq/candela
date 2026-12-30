#!/bin/sh
# Builds "Candela Widget.app" next to this script.
#   VERSION        version shown in the app's Info.plist (default: 0.0.0)
#   ARCHS          space-separated architectures (default: this Mac's)
#   SIGN_IDENTITY  codesign identity (default: ad-hoc)
set -eu
cd "$(dirname "$0")"
version=${VERSION:-0.0.0}
archs=${ARCHS:-$(uname -m)}
app="Candela Widget.app/Contents"
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
mkdir -p "$app/MacOS"
for arch in $archs; do
  swiftc -O -parse-as-library -swift-version 5 -target "$arch-apple-macosx14.0" CandelaWidget.swift -o "$out/$arch"
done
lipo -create "$out"/* -output "$app/MacOS/CandelaWidget"
cat > "$app/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>com.candelahq.widget</string>
<key>CFBundleName</key><string>Candela Widget</string>
<key>CFBundleExecutable</key><string>CandelaWidget</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleShortVersionString</key><string>$version</string>
<key>LSMinimumSystemVersion</key><string>14.0</string>
<key>LSUIElement</key><true/>
<key>NSAppTransportSecurity</key><dict><key>NSAllowsLocalNetworking</key><true/></dict>
</dict></plist>
PLIST
if [ -n "${SIGN_IDENTITY:-}" ]; then
  # Notarization needs the hardened runtime and a timestamp.
  codesign --force --options runtime --timestamp --sign "$SIGN_IDENTITY" "Candela Widget.app"
else
  codesign --force --sign - "Candela Widget.app"
fi
