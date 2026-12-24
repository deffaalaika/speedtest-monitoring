#!/usr/bin/env bash
# Wait until the monitor answers where .env puts it, and fail when it does not. A loaded agent proves
# nothing: launchd keeps restarting an app that stops at once.
# Usage: scripts/wait-up.sh <.env file>     (WAIT=seconds, default 15: launchd holds a restart back for 10)
set -euo pipefail

ENV="${1:?usage: wait-up.sh <.env file>}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PORT="$(sh "$ROOT/scripts/port.sh" "$ENV")"
URL="http://$(sh "$ROOT/scripts/port.sh" "$ENV" BIND):$PORT/api/data?hours=1"

end=$((SECONDS + ${WAIT:-15}))
while :; do
  # The answer has to be the monitor's own: another program may have the port.
  # No grep -q: it stops reading early, and pipefail would count curl's broken pipe as a failure.
  curl -gfsS -m 2 --noproxy '*' -H 'Host: localhost' "$URL" 2>/dev/null | grep '"retest_at"' >/dev/null && exit 0
  [ "$SECONDS" -lt "$end" ] || break
  sleep 0.5
done
echo "speedtest-monitoring did not come up on port $PORT, see $ROOT/data/app.log" >&2
exit 1
