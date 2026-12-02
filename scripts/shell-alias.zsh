# Source this from ~/.zshrc:  source /path/to/speedtest-monitoring/scripts/shell-alias.zsh
# `speed-monitoring` opens the dashboard, starting the service first if it is not running.
speed-monitoring() {
  local label=local.speedtest-monitoring dom="gui/$(id -u)" port=8765 i
  local root="${${(%):-%x}:A:h:h}"
  [ -f "$root/.env" ] && port="$(grep -E '^PORT=' "$root/.env" | cut -d= -f2 | grep . || echo 8765)"
  _sm_up() { lsof -nP -iTCP:"$port" -sTCP:LISTEN >/dev/null 2>&1 }
  if ! _sm_up; then
    echo "service mati, start dulu..."
    launchctl print "$dom/$label" >/dev/null 2>&1 || \
      launchctl bootstrap "$dom" ~/Library/LaunchAgents/$label.plist 2>/dev/null
    launchctl kickstart "$dom/$label" >/dev/null 2>&1
    for i in {1..20}; do _sm_up && break; sleep 1; done
    if ! _sm_up; then
      echo "gagal start service, cek $root/data/app.log" >&2
      unfunction _sm_up; return 1
    fi
  fi
  unfunction _sm_up
  open "http://localhost:$port"
}
