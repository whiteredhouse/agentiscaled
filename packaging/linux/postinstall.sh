#!/bin/sh
# Installs and loads the node's AppArmor profile for bubblewrap where
# AppArmor refuses user namespaces to programs without one, so that the
# node's sandbox can start. Elsewhere it does nothing: an older AppArmor
# can't parse the profile.
#
# A system may have a profile for bubblewrap already, as Ubuntu 26.04. With
# two that match a program as closely AppArmor applies neither, and
# bubblewrap stops working for every program. Which of them it takes depends
# on their patterns and on the kernel, so the script doesn't work that out: it
# starts bubblewrap, and keeps the node's profile only where that helps.
set -e
profile=/usr/share/agentiscaled/apparmor/agentiscale-bwrap
target=/etc/apparmor.d/agentiscale-bwrap

# starts says whether bubblewrap can make a sandbox as the node's does, for a
# user without privileges.
starts() {
  timeout 20 setpriv --reuid=65534 --regid=65534 --clear-groups \
    /usr/bin/bwrap --unshare-user --unshare-net --ro-bind / / /bin/true >/dev/null 2>&1
}

# unload takes the node's profile out of the kernel, by its file or else by
# its name, and fails unless it is known to be out. One that was never loaded
# is.
unload() {
  removed=no
  if command -v apparmor_parser >/dev/null 2>&1 && apparmor_parser -R "$target" 2>/dev/null; then
    removed=yes
  elif { printf %s agentiscale-bwrap >/sys/kernel/security/apparmor/.remove; } 2>/dev/null; then
    removed=yes
  fi
  if loaded=$(cat /sys/kernel/security/apparmor/profiles 2>/dev/null); then
    case "$loaded" in *"agentiscale-bwrap ("*) return 1 ;; *) return 0 ;; esac
  fi
  [ "$removed" = yes ]
}

# leave_out removes the node's profile. Its file stays while it is loaded: it
# is what unloads it.
leave_out() {
  if unload; then
    rm -f "$target"
  else
    echo "agentiscaled: could not unload $target, which may stop bubblewrap for every program; run 'sudo apparmor_parser -R $target && sudo rm $target'" >&2
    exit 0
  fi
}

if [ "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null)" != 1 ] || [ ! -f "$profile" ]; then
  exit 0
fi
if [ ! -f "$target" ] && starts; then
  exit 0
fi
cp "$profile" "$target"
in_kernel=no
if command -v apparmor_parser >/dev/null 2>&1 && apparmor_parser -r -W "$target"; then
  in_kernel=yes
  if starts; then
    exit 0
  fi
  if [ -x /usr/bin/bwrap ] && command -v setpriv >/dev/null 2>&1; then
    leave_out
    starts || echo "agentiscaled: bubblewrap starts neither with the node's AppArmor profile nor without it, so the profile is left out; the node says what stops it when it starts an agent" >&2
    exit 0
  fi
fi
# Nothing to try it with, as before bubblewrap is installed, or while an image
# is built: go by the profile Ubuntu ships.
if [ -f /etc/apparmor.d/bwrap-userns-restrict ] && [ ! -e /etc/apparmor.d/disable/bwrap-userns-restrict ]; then
  leave_out
elif [ "$in_kernel" = no ]; then
  echo "agentiscaled: could not load $target; run 'sudo apparmor_parser -r $target'" >&2
fi
exit 0
