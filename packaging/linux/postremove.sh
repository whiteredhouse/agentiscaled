#!/bin/sh
# Removes the node's AppArmor profile for bubblewrap with the package. An
# upgrade keeps it: the new package's postinstall replaces it.
set -e
case "$1" in
  upgrade|1) exit 0 ;;
esac
target=/etc/apparmor.d/agentiscale-bwrap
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

if [ -f "$target" ]; then
  unload || echo "agentiscaled: could not unload the AppArmor profile agentiscale-bwrap; unload it with 'printf %s agentiscale-bwrap | sudo tee /sys/kernel/security/apparmor/.remove', which needs no file of it, or restart the system" >&2
  rm -f "$target"
fi
exit 0
