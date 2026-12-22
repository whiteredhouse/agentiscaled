#!/bin/sh
# Installs and loads the node's AppArmor profile for bubblewrap where
# AppArmor refuses user namespaces to programs without one, so that the
# node's sandbox can start. Elsewhere it does nothing: an older AppArmor
# can't parse the profile.
set -e
profile=/usr/share/agentiscaled/apparmor/agentiscale-bwrap
target=/etc/apparmor.d/agentiscale-bwrap
if [ "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null)" = 1 ] && [ -f "$profile" ]; then
  cp "$profile" "$target"
  if command -v apparmor_parser >/dev/null 2>&1; then
    apparmor_parser -r -W "$target" || echo "agentiscaled: could not load $target; run 'sudo apparmor_parser -r $target'" >&2
  fi
fi
exit 0
