#!/bin/sh
# Builds "Candela Widget.app" next to this script.
set -eu
cd "$(dirname "$0")"
app="Candela Widget.app/Contents"
mkdir -p "$app/MacOS"
swiftc -O -parse-as-library -swift-version 5 -target "$(uname -m)-apple-macosx14.0" CandelaWidget.swift -o "$app/MacOS/CandelaWidget"
cat > "$app/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>com.candelahq.widget</string>
<key>CFBundleName</key><string>Candela Widget</string>
<key>CFBundleExecutable</key><string>CandelaWidget</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleShortVersionString</key><string>1.0</string>
<key>LSMinimumSystemVersion</key><string>14.0</string>
<key>LSUIElement</key><true/>
<key>NSAppTransportSecurity</key><dict><key>NSAllowsLocalNetworking</key><true/></dict>
</dict></plist>
PLIST
codesign --force --sign - "Candela Widget.app"
