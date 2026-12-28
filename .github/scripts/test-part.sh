#!/bin/sh
# Runs one part of the test suite, so that CI can run the parts side by side:
#
#   test-part.sh others [build flags]   every package but internal/node
#   test-part.sh 2/3 [build flags]      the second of three parts of
#                                       internal/node, which takes longer
#                                       than all the others together
#
# internal/node's tests are dealt out in the order the test binary lists
# them, so each is in exactly one part, a new one too.
set -eu

part=$1; shift
cd "$(dirname "$0")/../.."

if [ "$part" = others ]; then
	packages=$(go list ./...)
	exec go test -count=1 "$@" $(printf '%s\n' "$packages" | grep -v '/internal/node$')
fi

index=${part%/*} parts=${part#*/}
[ "$index" -ge 1 ] && [ "$index" -le "$parts" ]
binary=$(mktemp -d)/node.test
go test -c "$@" -o "$binary" ./internal/node
# TestGrokAcrossNodes builds the programs, without these flags. Whichever
# part it is in, all of them do, as they share a cache that any may save.
go build ./cmd/...
cd internal/node # where go test runs them
all=$("$binary" -test.list .)
tests=$(printf '%s\n' "$all" | awk -v i="$index" -v n="$parts" 'NR % n == i % n')
[ -n "$tests" ]
echo "part $part of internal/node: $(printf '%s\n' "$tests" | wc -l) of $(printf '%s\n' "$all" | wc -l) tests"
exec "$binary" -test.paniconexit0 -test.timeout=10m -test.run "^($(printf '%s\n' "$tests" | paste -s -d '|' -))\$"
