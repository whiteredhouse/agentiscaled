#!/bin/sh
# install.sh DIR installs the pinned Claude Code CLI (pin.env) for this
# machine's platform as DIR/claude, checked against its SHA-256 and its
# version line, and prints its path.
set -eu
here=$(dirname "$0")
. "$here/pin.env"
dir=$1
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) platform=linux-x64 sum=$CLAUDE_PINNED_SHA256_LINUX_X64 ;;
  Linux-aarch64) platform=linux-arm64 sum=$CLAUDE_PINNED_SHA256_LINUX_ARM64 ;;
  Darwin-arm64) platform=darwin-arm64 sum=$CLAUDE_PINNED_SHA256_DARWIN_ARM64 ;;
  *) echo "install.sh: no pinned Claude Code for $(uname -s) $(uname -m)" >&2; exit 1 ;;
esac
mkdir -p "$dir"
curl --fail --location --retry 3 --silent --show-error \
  "$CLAUDE_DIST/$CLAUDE_PINNED/$platform/claude" -o "$dir/claude"
printf '%s  %s\n' "$sum" "$dir/claude" | shasum -a 256 -c - >&2
chmod +x "$dir/claude"
test "$("$dir/claude" --version)" = "$CLAUDE_PINNED_VERSION_LINE"
echo "$dir/claude"
