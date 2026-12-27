#!/bin/sh
# bench/premove.sh is excluded: it drives the pre-1.0 build, whose names predate the rename.
# Fails when a name from the proof of concept (POC_, daiv.poc, daiv-poc, poc-, poc/) is left in the tree.
cd "$(git rev-parse --show-toplevel)" || exit 1
hits=$(git grep -nIE 'POC_|daiv\.poc|daiv-poc|\bpoc-|(^|[^a-z])poc/' -- ':!docs/rewrite' ':!CHANGELOG.md' ':!scripts/check-names.sh' ':!bench/premove.sh')
if [ -n "$hits" ]; then
	printf '%s\n' "$hits" >&2
	echo "check-names: poc names are left" >&2
	exit 1
fi
# A path in someone's home directory works on their machine only; the listed users are the containers'.
homes=$(git grep -nIoE '(/home|/Users)/[A-Za-z0-9._-]+/' -- ':!docs/rewrite' ':!CHANGELOG.md' |
	grep -vE '/home/(app|bench|browser|daiv-sandbox)/$')
if [ -n "$homes" ]; then
	printf '%s\n' "$homes" >&2
	echo "check-names: paths in a home directory" >&2
	exit 1
fi
