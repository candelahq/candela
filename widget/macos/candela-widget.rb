# Template for Casks/candela-widget.rb in candelahq/homebrew-tap.
# widget-release.yml fills in the version and sha256 on each release.
cask "candela-widget" do
  version "0.0.0"
  sha256 "0000000000000000000000000000000000000000000000000000000000000000"

  url "https://github.com/candelahq/candela/releases/download/widget-v#{version}/CandelaWidget-macos-universal.zip"
  name "Candela Widget"
  desc "Menu bar widget for Candela spend and budget"
  homepage "https://github.com/candelahq/candela/tree/main/widget/macos"

  depends_on macos: :sonoma

  app "Candela Widget.app"

  # Ad-hoc signed (no Apple Developer ID yet), so Gatekeeper would block it.
  # Remove this block once the app is notarized.
  postflight_steps do
    run "/usr/bin/xattr",
        args: ["-dr", "com.apple.quarantine", "{{appdir}}/Candela Widget.app"]
  end

  uninstall quit: "com.candelahq.widget"

  zap trash: "~/Library/Preferences/com.candelahq.widget.plist"

  caveats <<~EOS
    The widget reads from the local Candela proxy, so `candela` must be installed,
    signed in and running:
      brew install candelahq/tap/candela
  EOS
end
