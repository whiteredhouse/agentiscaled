#!/bin/sh
# Removes the node's AppArmor profile with the package. An upgrade keeps it:
# the new package's postinstall replaces it.
case "$1" in
  remove|purge|0) ;;
  *) exit 0 ;;
esac
target=/etc/apparmor.d/agentiscaled
if [ -f "$target" ]; then
  # Where it can't be unloaded, it is for a program that is gone, until the
  # system restarts.
  apparmor_parser -R "$target" 2>/dev/null
  rm -f "$target"
fi
exit 0
