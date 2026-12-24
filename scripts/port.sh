#!/bin/sh
# Print the dashboard port set in a .env file, or the default. Reads the line like the app does:
# spaces, quotes and a comment after the value are not part of it.
# Usage: scripts/port.sh <.env file>
port="$(sed -nE "s/^[[:space:]]*PORT[[:space:]]*=[[:space:]]*[\"']?([0-9]+).*/\1/p" "$1" 2>/dev/null | head -n 1)"
echo "${port:-8765}"
