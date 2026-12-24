# Source this from ~/.zshrc:  source /path/to/speedtest-monitoring/scripts/shell-alias.zsh
# `speed-monitoring` opens the dashboard, starting the service first if it is not running.
speed-monitoring() {
  local label=local.speedtest-monitoring dom="gui/$(id -u)" i
  local root="${${(%):-%x}:A:h:h}"
  local port="$(sh "$root/scripts/port.sh" "$root/.env")"
  _sm_up() { lsof -nP -iTCP:"$port" -sTCP:LISTEN >/dev/null 2>&1 }
  if ! _sm_up; then
    echo "the monitor is not running, starting it..."
    launchctl print "$dom/$label" >/dev/null 2>&1 || \
      launchctl bootstrap "$dom" ~/Library/LaunchAgents/$label.plist 2>/dev/null
    launchctl kickstart "$dom/$label" >/dev/null 2>&1
    for i in {1..20}; do _sm_up && break; sleep 1; done
    if ! _sm_up; then
      echo "the monitor did not start, see $root/data/app.log" >&2
      unfunction _sm_up; return 1
    fi
  fi
  unfunction _sm_up
  open "http://localhost:$port"
}
