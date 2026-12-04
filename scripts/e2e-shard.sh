#!/bin/sh
# Run shard I of N of the Go e2e flows (internal/e2e), dealing the tests out
# round-robin by name so the shards stay even. The portal (TestWebPortal)
# has its own CI job and is left out.
#   scripts/e2e-shard.sh 2 4 [extra go test flags]
set -eu
i=$1 n=$2
shift 2
names=$(go test -list '^Test' ./internal/e2e/ | grep '^Test' | grep -v '^TestWebPortal$' | sort)
pick=$(printf '%s\n' "$names" | awk -v i="$i" -v n="$n" '(NR - 1) % n == i - 1' | paste -sd '|' -)
if [ -z "$pick" ]; then
	echo "e2e shard $i/$n: no tests"
	exit 0
fi
echo "e2e shard $i/$n: $pick"
exec go test ./internal/e2e/ -run "^($pick)\$" -count=1 "$@"
