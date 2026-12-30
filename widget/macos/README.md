# Candela menu bar widget (macOS)

Shows what you have spent today in the menu bar. Click it for your budget, burn rate, recent days and usage by model.

| Overview | Usage by model | Close to the limit |
|---|---|---|
| <img src="screenshots/overview.png" width="250" alt="Panel with today's spend, budget left and recent days"> | <img src="screenshots/models.png" width="250" alt="Panel with usage by model open, showing cost, calls and tokens"> | <img src="screenshots/warning.png" width="250" alt="Panel in red, on pace to go over budget"> |

*The screenshots use made-up data.*

It is a single Swift file with no dependencies. For traces, the model catalog and settings, use
[Candela Desktop](https://github.com/candelahq/candela-desktop).

## Install

You need macOS 14 or later, the Xcode Command Line Tools (`xcode-select --install`), and `candela` signed in to a server and
running.

```bash
./build.sh
mv "Candela Widget.app" /Applications/
open "/Applications/Candela Widget.app"
```

To start it at login, add it in System Settings → General → Login Items.

## How it works

The widget calls the local proxy (`http://127.0.0.1:8181`) and never handles credentials itself.

| Call | Used for | When |
|---|---|---|
| `UserService/GetMyBudget` | Spend, budget, forecast and recent days | Every minute, and when the panel opens |
| `DashboardService/GetMyUsage` | Usage by model | When that section is open and the panel is showing |
| `DashboardService/GetMyUsage` | Today's total | With `GetMyBudget`, only if the budget doesn't cover it: grants in use, no budget, or a weekly or monthly one |

Recent days show what was charged to the budget. Candela doesn't include grant spend in that history.

If your proxy uses another port, set it and restart the widget:

```bash
defaults write com.candelahq.widget base http://127.0.0.1:9000
```

## Development

Run the tests with `./test.sh`.

Render the panel to an image without opening the app:

```bash
"Candela Widget.app/Contents/MacOS/CandelaWidget" --snapshot panel.png
```

Add `-modelsOpen YES` to open the model section, or `-base <url>` to use another server.

## Releasing

Run the [Widget Release workflow](../../.github/workflows/widget-release.yml) by hand first: it builds and packages the app without
publishing. Then push a tag:

```bash
git tag widget-v1.0.0
git push origin widget-v1.0.0
```

This creates a GitHub release with a universal app and updates the `candela-widget` Homebrew cask. Tags with a suffix, such as
`widget-v1.0.0-rc.1`, are marked as pre-releases and leave the cask alone.

Releases are ad-hoc signed for now. With an Apple Developer ID, set `SIGN_IDENTITY` for `build.sh` in the workflow, then add
notarization after it.
