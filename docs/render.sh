#!/usr/bin/env bash
# Renders the README images from their HTML sources with headless Chrome (2× for sharp text).
set -euo pipefail
cd "$(dirname "$0")"
CHROME="${CHROME:-/Applications/Google Chrome.app/Contents/MacOS/Google Chrome}"
PROFILE="$(mktemp -d)"; trap 'rm -rf "$PROFILE"' EXIT
shot() { # file width height [chrome flags]
  "$CHROME" --headless=new --user-data-dir="$PROFILE" --hide-scrollbars --force-device-scale-factor=2 \
    --window-size="$2,$3" "${@:4}" --screenshot="$PWD/${1%.html}.png" "file://$PWD/$1" >/dev/null 2>&1
  echo "rendered ${1%.html}.png"
}
shot hero.html 1280 760
shot menu.html 720 460
shot rules.html 640 550 --force-dark-mode
