#!/bin/sh
# Installs and loads the node's AppArmor profile where AppArmor refuses user
# namespaces to programs without one, so that the node's sandbox can start.
# Elsewhere it does nothing: an older AppArmor can't parse the profile. The
# package installs all the same where this fails, as while an image is built;
# the node then says what is missing when it starts an agent.
profile=/usr/share/agentiscaled/apparmor/agentiscaled
target=/etc/apparmor.d/agentiscaled
if [ "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null)" = 1 ] && [ -d /etc/apparmor.d ]; then
  if ! cp "$profile" "$target" || ! apparmor_parser -r -W "$target"; then
    echo "agentiscaled: could not load the AppArmor profile $target, which the node's sandbox needs; run 'sudo apparmor_parser -r $target'" >&2
  fi
fi
exit 0
