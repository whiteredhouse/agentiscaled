#!/bin/sh
# install.sh DIR installs the pinned Grok Build CLI (pin.env) as DIR/grok,
# checked against its SHA-256 and its version line, and prints its path.
set -eu
here=$(dirname "$0")
. "$here/pin.env"
dir=$1
mkdir -p "$dir"
curl --fail --location --retry 3 --silent --show-error \
  "https://x.ai/cli/grok-$GROK_PINNED-linux-x86_64" -o "$dir/grok"
printf '%s  %s\n' "$GROK_PINNED_SHA256" "$dir/grok" | sha256sum -c - >&2
chmod +x "$dir/grok"
test "$("$dir/grok" --version)" = "$GROK_PINNED_VERSION_LINE"
echo "$dir/grok"
