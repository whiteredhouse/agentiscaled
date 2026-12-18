#!/bin/sh
# install.sh DIR installs the pinned Antigravity CLI (pin.env) as DIR/agy,
# checked against the SHA-256 of its archive and its version line, and
# prints its path. Runs should set AGY_CLI_DISABLE_AUTO_UPDATE=1, so that
# agy does not replace itself.
set -eu
here=$(dirname "$0")
. "$here/pin.env"
dir=$1
mkdir -p "$dir"
archive="$dir/agy.tar.gz"
curl --fail --location --retry 3 --silent --show-error \
  "https://storage.googleapis.com/antigravity-public/antigravity-cli/$AGY_PINNED/linux-x64/cli_linux_x64.tar.gz" \
  -o "$archive"
printf '%s  %s\n' "$AGY_PINNED_SHA256" "$archive" | sha256sum -c - >&2
tar -xzf "$archive" -C "$dir" antigravity
rm "$archive"
mv "$dir/antigravity" "$dir/agy"
chmod +x "$dir/agy"
test "$(AGY_CLI_DISABLE_AUTO_UPDATE=1 "$dir/agy" --version)" = "$AGY_PINNED_VERSION_LINE"
echo "$dir/agy"
