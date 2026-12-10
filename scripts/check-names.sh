#!/bin/sh
# Fails when a name from the proof of concept (POC_, daiv.poc, daiv-poc, poc-, poc/) is left in the tree.
cd "$(git rev-parse --show-toplevel)" || exit 1
hits=$(git grep -nIE 'POC_|daiv\.poc|daiv-poc|\bpoc-|(^|[^a-z])poc/' -- ':!docs/rewrite' ':!CHANGELOG.md' ':!scripts/check-names.sh')
if [ -n "$hits" ]; then
	printf '%s\n' "$hits" >&2
	echo "check-names: poc names are left" >&2
	exit 1
fi
