#!/bin/sh
# Removes the node's AppArmor profile for bubblewrap with the package. An
# upgrade keeps it: the new package's postinstall replaces it.
set -e
case "$1" in
  upgrade|1) exit 0 ;;
esac
target=/etc/apparmor.d/agentiscale-bwrap
if [ -f "$target" ]; then
  if command -v apparmor_parser >/dev/null 2>&1; then
    apparmor_parser -R "$target" 2>/dev/null || true
  fi
  rm -f "$target"
fi
exit 0
