#!/bin/sh
# install.sh DIR installs the pinned Claude Code CLI (pin.env) as
# DIR/claude, checked against its SHA-256 and its version line, and prints
# its path.
set -eu
here=$(dirname "$0")
. "$here/pin.env"
dir=$1
mkdir -p "$dir"
curl --fail --location --retry 3 --silent --show-error \
  "$CLAUDE_DIST/$CLAUDE_PINNED/linux-x64/claude" -o "$dir/claude"
printf '%s  %s\n' "$CLAUDE_PINNED_SHA256" "$dir/claude" | sha256sum -c - >&2
chmod +x "$dir/claude"
test "$("$dir/claude" --version)" = "$CLAUDE_PINNED_VERSION_LINE"
echo "$dir/claude"
