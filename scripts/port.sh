#!/bin/sh
# Print the dashboard port set in a .env file, or the default. Follows the app's own rules (config.go):
# the first PORT line counts, even an empty one; quotes and a comment after the value are not part of it;
# and a value that is not a number means the default.
# Usage: scripts/port.sh <.env file>
port="$(awk '
function trim(s) { gsub(/^[[:space:]]+|[[:space:]]+$/, "", s); return s }
function value(s,   t, q, i, rest) {
  t = trim(s); q = substr(t, 1, 1)
  if (q == "\"" || q == "\047")
    for (i = 2; i <= length(t); i++) {
      rest = substr(t, i + 1)
      if (substr(t, i, 1) == q && (rest == "" || rest ~ /^[ \t][[:space:]]*#/)) return trim(substr(t, 2, i - 2))
    }
  sub(/[ \t]#.*/, "", s)
  s = trim(s); gsub(/^["\047]+|["\047]+$/, "", s)
  return trim(s)
}
{ line = trim($0); eq = index(line, "=") }
line !~ /^#/ && eq && trim(substr(line, 1, eq - 1)) == "PORT" {
  v = value(substr(line, eq + 1))
  if (v ~ /^[+-]?([0-9]+\.?[0-9]*|\.[0-9]+)([eE][+-]?[0-9]+)?$/) printf "%d\n", v
  exit
}' "$1" 2>/dev/null)"
echo "${port:-8765}"
