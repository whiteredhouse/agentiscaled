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

# attached writes what file $1's profiles are attached to, each as a regular
# expression of its paths: AppArmor's patterns, as /{usr/,}bin/bwrap. Only a
# header at the start of a line counts: an indented one is a child profile,
# for the program of the profile it is in alone.
attached() {
  sed -nE \
    -e 's/^(profile[[:space:]]+(("[^"]*"|[^[:space:]"]+)[[:space:]]+)?)?"?([/@][^[:space:]"#]*)"?([[:space:]][^#]*)?[[:space:]]\{[[:space:]]*(#.*)?$/\4/p' "$1" | sed -E \
    -e 's/@\{bin\}/\/{,usr\/}{,s}bin/g' \
    -e 's/[.+()|^$]/\\&/g' \
    -e 's/\{/(/g' -e 's/\}/)/g' -e 's/,/|/g' \
    -e 's/\?/[^\/]/g' -e 's/\*\*/<any>/g' -e 's/\*/[^\/]*/g' -e 's/<any>/.*/g'
}

# has_profile says whether another profile that AppArmor loads is for
# /usr/bin/bwrap, the program the node's is for. As apparmor_parser does, it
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

if [ "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null)" = 1 ] && [ -f "$profile" ]; then
  if has_profile; then
    # Ours may be there from before the system had its own.
    if [ -f "$target" ]; then
      if command -v apparmor_parser >/dev/null 2>&1; then
        apparmor_parser -R "$target" 2>/dev/null || true
      fi
      rm -f "$target"
    fi
    exit 0
  fi
  cp "$profile" "$target"
  if command -v apparmor_parser >/dev/null 2>&1; then
    apparmor_parser -r -W "$target" || echo "agentiscaled: could not load $target; run 'sudo apparmor_parser -r $target'" >&2
  fi
fi
exit 0
