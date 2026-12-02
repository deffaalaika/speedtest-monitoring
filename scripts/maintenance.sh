#!/usr/bin/env bash
# Restart the monitor when its process is older than MAX_DAYS (default 7) and rotate data/app.log.
# Age is the process start time, so a reboot resets the count. Run hourly by the maintenance LaunchAgent.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MAX_DAYS="${MAX_DAYS:-7}"
LABEL="local.speedtest-monitoring"
LOG="$ROOT/data/app.log"

pid="$(launchctl print "gui/$(id -u)/$LABEL" 2>/dev/null | awk '/^[[:space:]]*pid = /{print $3; exit}')"
[ -n "${pid:-}" ] || exit 0   # not running; KeepAlive handles it

et="$(ps -o etime= -p "$pid" | tr -d ' ')"   # [[dd-]hh:]mm:ss
case "$et" in *-*) days="${et%%-*}" ;; *) days=0 ;; esac
days=$((10#$days))
[ "$days" -lt "$MAX_DAYS" ] && exit 0

echo "$(date '+%F %T') process age ${days}d >= ${MAX_DAYS}d, rotating log and restarting"
[ -f "$LOG" ] && mv -f "$LOG" "$LOG.1"
launchctl kickstart -k "gui/$(id -u)/$LABEL"
