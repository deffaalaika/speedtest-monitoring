#!/usr/bin/env bash
# Install (or reinstall) the macOS LaunchAgent so the monitor starts at login and restarts if it crashes.
# Usage: scripts/install-launchd.sh        (run from anywhere; builds the binary first)
set -euo pipefail

# Reload an agent: bootout is asynchronous, so wait until it is gone before bootstrap
# (an immediate bootstrap can fail with "Input/output error"), and retry a few times.
reload_agent() {
  local label="$1" plist="$2" i
  launchctl bootout "gui/$(id -u)/$label" 2>/dev/null || true
  for i in {1..20}; do
    launchctl print "gui/$(id -u)/$label" >/dev/null 2>&1 || break
    sleep 0.5
  done
  for i in 1 2 3 4 5; do
    launchctl bootstrap "gui/$(id -u)" "$plist" 2>/dev/null && return 0
    sleep 1
  done
  launchctl bootstrap "gui/$(id -u)" "$plist"   # last try, show the real error
}

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
LABEL="local.speedtest-monitoring"
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"

[ -f "$ROOT/.env" ] || { echo "Missing $ROOT/.env, copy .env.example to .env and fill it in first." >&2; exit 1; }

(cd "$ROOT" && go build -ldflags "-s -w" -o speedtest-monitoring .)
mkdir -p "$ROOT/data" "$HOME/Library/LaunchAgents"
sed -e "s#__BINARY__#$ROOT/speedtest-monitoring#g" -e "s#__WORKDIR__#$ROOT#g" \
  "$ROOT/deploy/$LABEL.plist.example" > "$PLIST"

reload_agent "$LABEL" "$PLIST"
# Maintenance agent: hourly check, restarts after 7 days of uptime and rotates app.log.
MLABEL="$LABEL.maint"
MPLIST="$HOME/Library/LaunchAgents/$MLABEL.plist"
chmod +x "$ROOT/scripts/maintenance.sh"
sed -e "s#__WORKDIR__#$ROOT#g" "$ROOT/deploy/$MLABEL.plist.example" > "$MPLIST"
reload_agent "$MLABEL" "$MPLIST"

"$ROOT/scripts/wait-up.sh" "$ROOT/.env"
echo "Installed. Dashboard: http://localhost:$(sh "$ROOT/scripts/port.sh" "$ROOT/.env")"
echo "Logs: $ROOT/data/app.log"
