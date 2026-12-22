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
# starts bubblewrap without the node's profile and then with it, and
#
#   - leaves the node's out where bubblewrap starts without it;
#   - installs it where bubblewrap starts only with it;
#   - leaves everything as it was where bubblewrap starts neither way.
#
# So an upgrade ends as a new install does, and nothing goes, or comes, that
# isn't seen to work.
set -e
profile=/usr/share/agentiscaled/apparmor/agentiscale-bwrap
target=/etc/apparmor.d/agentiscale-bwrap
kernel=/sys/kernel/security/apparmor

# starts says whether bubblewrap can make a sandbox as the node's does, for a
# user without privileges. A failure may be a passing one, so it tries twice.
starts() {
  try || { sleep 1; try; }
}
try() {
  timeout 20 setpriv --reuid=65534 --regid=65534 --clear-groups \
    /usr/bin/bwrap --unshare-user --unshare-net --ro-bind / / /bin/true >/dev/null 2>&1
}

# unload takes the node's profile out of the kernel, by its file or else by
# its name, and fails unless it is known to be out. One that was never loaded
# is.
unload() {
  removed=no
  if command -v apparmor_parser >/dev/null 2>&1 && apparmor_parser -R "$profile" 2>/dev/null; then
    removed=yes
  elif { printf %s agentiscale-bwrap >"$kernel/.remove"; } 2>/dev/null; then
    removed=yes
  fi
  if loaded=$(cat "$kernel/profiles" 2>/dev/null); then
    case "$loaded" in *"agentiscale-bwrap ("*) return 1 ;; *) return 0 ;; esac
  fi
  [ "$removed" = yes ]
}

say() {
  echo "agentiscaled: $*" >&2
}
by_name="printf %s agentiscale-bwrap | sudo tee $kernel/.remove"

if [ "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null)" != 1 ] || [ ! -f "$profile" ]; then
  exit 0
fi

if [ ! -x /usr/bin/bwrap ] || [ ! -r "$kernel/profiles" ] ||
  ! command -v setpriv >/dev/null 2>&1 || ! command -v apparmor_parser >/dev/null 2>&1; then
  # Nothing to try it with, as before bubblewrap is installed, or while an
  # image is built: go by the profile Ubuntu ships, which the node's clashes
  # with.
  if [ -f /etc/apparmor.d/bwrap-userns-restrict ] && [ ! -e /etc/apparmor.d/disable/bwrap-userns-restrict ]; then
    if [ -f "$target" ]; then
      # Without the kernel's list there is none to unload it from here.
      if [ ! -r "$kernel/profiles" ] || unload; then
        rm -f "$target"
      else
        say "could not unload $target, which clashes with the system's AppArmor profile for bubblewrap; run '$by_name && sudo rm $target'"
      fi
    fi
    exit 0
  fi
  cp "$profile" "$target"
  if ! command -v apparmor_parser >/dev/null 2>&1 || ! apparmor_parser -r -W "$target"; then
    say "could not load $target; run 'sudo apparmor_parser -r $target'"
  fi
  exit 0
fi

# restore puts the kernel back as it was. The files change only once the
# outcome is known, so they need nothing.
restore() {
  if [ -f "$target" ]; then
    apparmor_parser -r -W "$target" || say "could not load $target; run 'sudo apparmor_parser -r $target'"
  else
    unload || say "could not unload the AppArmor profile agentiscale-bwrap; run '$by_name'"
  fi
}

if [ -f "$target" ] && ! apparmor_parser -r -W "$profile"; then
  # Once out, the one before might not come back in either.
  say "could not load the AppArmor profile $profile, so the one before stays as it was"
  exit 0
fi
trap 'trap "" HUP INT TERM; restore; exit 1' HUP INT TERM
if ! unload; then
  # There is no telling how bubblewrap does without it.
  starts || say "could not unload the AppArmor profile agentiscale-bwrap, and bubblewrap does not start with it; run '$by_name' and install the package again"
  exit 0
fi
if starts; then
  rm -f "$target"
  exit 0
fi
if apparmor_parser -r -W "$profile" && starts; then
  cp "$profile" "$target"
  exit 0
fi
restore
say "bubblewrap starts neither with the node's AppArmor profile nor without it, so the profiles stay as they were; the node says what stops it when it starts an agent"
exit 0
