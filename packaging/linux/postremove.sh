#!/bin/sh
# Removes the node's AppArmor profile with the package. An upgrade keeps it:
# the new package's postinstall replaces it.
case "$1" in
  remove|purge|0) ;;
  *) exit 0 ;;
esac
target=/etc/apparmor.d/agentiscaled
if [ -f "$target" ]; then
  # The kernel's list has the last word: a profile that was never loaded
  # can't be unloaded either.
  apparmor_parser -R "$target" 2>/dev/null
  if grep -q '^agentiscaled (' /sys/kernel/security/apparmor/profiles 2>/dev/null; then
    echo "agentiscaled: could not unload the AppArmor profile agentiscaled; run 'printf %s agentiscaled | sudo tee /sys/kernel/security/apparmor/.remove', or restart the system" >&2
  fi
  rm -f "$target"
fi
exit 0
