#!/bin/sh
# Installs and loads the node's AppArmor profile for bubblewrap where
# AppArmor refuses user namespaces to programs without one, so that the
# node's sandbox can start. Elsewhere it does nothing: an older AppArmor
# can't parse the profile. A system that has a profile for bubblewrap, as
# Ubuntu 26.04, keeps its own alone: with two for one program AppArmor
# applies neither, and bubblewrap stops working for every program.
set -e
profile=/usr/share/agentiscaled/apparmor/agentiscale-bwrap
target=/etc/apparmor.d/agentiscale-bwrap

# attached writes which paths file $1's profiles take as closely as one path
# alone, each as a regular expression: AppArmor's patterns, as
# /{usr/,}bin/bwrap. Of the profiles whose pattern matches a program AppArmor
# applies the one that matches more of its path before a wildcard, so one with
# a wildcard, unless at its end, gives way to the node's: here a wildcard
# matches nothing. Only a header at the start of a line counts: an indented one
# is a child profile, for the program of the profile it is in alone.
attached() {
  sed -nE \
    -e 's/^(profile[[:space:]]+(("[^"]*"|[^[:space:]"]+)[[:space:]]+)?)?"?([/@][^[:space:]"#]*)"?([[:space:]][^#]*)?[[:space:]]\{[[:space:]]*(#.*)?$/\4/p' "$1" | sed -E \
    -e 's/@\{bin\}/\/{,usr\/}{,s}bin/g' \
    -e 's/\*+$//' -e 's/[.+*()|^$]/\\&/g' \
    -e 's/\{/(/g' -e 's/\}/)/g' -e 's/,/|/g' -e 's/\?/[^\/]/g'
}

# has_profile says whether another profile that AppArmor loads would clash with
# the node's, for /usr/bin/bwrap, or stand in for it. As apparmor_parser does, it
# passes over disabled profiles and what packages and editors leave behind.
# bwrapProfiles in internal/sandbox reads them alike.
has_profile() {
  for f in /etc/apparmor.d/*; do
    case "$f" in
      "$target" | */README | *~ | *.orig | *.rej | *.pacsave | *.pacnew | *.rpmnew | *.rpmsave | \
        *.dpkg-new | *.dpkg-old | *.dpkg-dist | *.dpkg-bak | *.dpkg-remove) continue ;;
    esac
    [ -f "$f" ] && [ ! -e "/etc/apparmor.d/disable/${f##*/}" ] || continue
    if attached "$f" | {
      while IFS= read -r paths; do
        if echo /usr/bin/bwrap | grep -qxE -e "$paths" 2>/dev/null; then exit 0; fi
      done
      exit 1
    }; then
      return 0
    fi
  done
  return 1
}

# unload takes the node's profile out of the kernel, and fails unless it is
# known to be out. One that was never loaded is.
unload() {
  removed=no
  if command -v apparmor_parser >/dev/null 2>&1 && apparmor_parser -R "$target" 2>/dev/null; then
    removed=yes
  fi
  if loaded=$(cat /sys/kernel/security/apparmor/profiles 2>/dev/null); then
    case "$loaded" in *"agentiscale-bwrap ("*) return 1 ;; *) return 0 ;; esac
  fi
  [ "$removed" = yes ]
}

if [ "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null)" = 1 ] && [ -f "$profile" ]; then
  if has_profile; then
    # Ours may be there from before the system had its own. Its file stays
    # while it is loaded: it is what unloads it, and what the node's message
    # about the clash goes by.
    if [ -f "$target" ]; then
      if unload; then
        rm -f "$target"
      else
        echo "agentiscaled: could not unload $target, which clashes with the system's AppArmor profile for bubblewrap and stops it for every program; run 'sudo apparmor_parser -R $target && sudo rm $target'" >&2
      fi
    fi
    exit 0
  fi
  cp "$profile" "$target"
  if command -v apparmor_parser >/dev/null 2>&1; then
    apparmor_parser -r -W "$target" || echo "agentiscaled: could not load $target; run 'sudo apparmor_parser -r $target'" >&2
  fi
fi
exit 0
