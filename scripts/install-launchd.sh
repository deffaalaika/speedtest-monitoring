#!/usr/bin/env bash
# Install (or reinstall) the macOS LaunchAgent so the monitor starts at login and restarts if it crashes.
# Usage: scripts/install-launchd.sh        (run from anywhere; builds the binary first)
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
LABEL="local.speedtest-monitoring"
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"

[ -f "$ROOT/.env" ] || { echo "Missing $ROOT/.env, copy .env.example to .env and fill it in first." >&2; exit 1; }

(cd "$ROOT" && go build -ldflags "-s -w" -o speedtest-monitoring .)
mkdir -p "$ROOT/data" "$HOME/Library/LaunchAgents"
sed -e "s#__BINARY__#$ROOT/speedtest-monitoring#g" -e "s#__WORKDIR__#$ROOT#g" \
  "$ROOT/deploy/$LABEL.plist.example" > "$PLIST"

launchctl bootout "gui/$(id -u)/$LABEL" 2>/dev/null || true
launchctl bootstrap "gui/$(id -u)" "$PLIST"
# Maintenance agent: hourly check, restarts after 7 days of uptime and rotates app.log.
MLABEL="$LABEL.maint"
MPLIST="$HOME/Library/LaunchAgents/$MLABEL.plist"
chmod +x "$ROOT/scripts/maintenance.sh"
sed -e "s#__WORKDIR__#$ROOT#g" "$ROOT/deploy/$MLABEL.plist.example" > "$MPLIST"
launchctl bootout "gui/$(id -u)/$MLABEL" 2>/dev/null || true
launchctl bootstrap "gui/$(id -u)" "$MPLIST"

echo "Installed. Dashboard: http://localhost:$(grep -E '^PORT=' "$ROOT/.env" | cut -d= -f2 | grep . || echo 8765)"
echo "Logs: $ROOT/data/app.log"
