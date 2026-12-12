#!/usr/bin/env bash
# Sourced by round3.sh. Drives the pre-1.0 build, whose names predate the rename.

PREMOVE_REV=843cb27
PREMOVE_PROJECT=daiv-sandbox-premove

premove_make() {
	local dir=$1
	shift
	COMPOSE_PROJECT_NAME=$PREMOVE_PROJECT make -C "$dir/poc" "$@"
}

# The old stack's upstream answers to upstream.poc.test; this tree's secrets and bench image expect upstream.sandbox.test.
premove_prepare() {
	local dir=$1
	git worktree add --detach "$dir" "$PREMOVE_REV" || return 1
	mkdir -p "$dir/poc/.secrets" "$dir/benchmarks/.cache"
	cp -p .secrets/* "$dir/poc/.secrets/" || return 1
	cp bench/.cache/django-django-*.tar.gz "$dir/benchmarks/.cache/" || return 1
	sed -i 's/aliases: \[upstream\.poc\.test\]/aliases: [upstream.poc.test, upstream.sandbox.test]/' "$dir/poc/compose.yml"
	grep -q 'upstream\.sandbox\.test' "$dir/poc/compose.yml"
}

premove_images() { premove_make "$1" images; }

premove_up() { POC_RUNTIME=$2 premove_make "$1" up; }

premove_down() {
	[ -d "$1/poc" ] || return 0
	premove_make "$1" down >/dev/null 2>&1 || true
}

premove_remove() {
	premove_down "$1"
	git worktree remove --force "$1" >/dev/null 2>&1 || true
	git worktree prune
	[ -n "$1" ] && [ -d "$1" ] && rm -rf "${1:?}"
	return 0
}
