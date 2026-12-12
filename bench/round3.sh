#!/usr/bin/env bash
set -uo pipefail

usage() {
	cat <<'EOF'
Usage: bench/round3.sh [--daiv-dir DIR] [--out DIR] [--allow-non-tsc] [--only STEP]... [--skip STEP]...

Round 3 of the benchmarks on a production-type host (see docs/rewrite/ROUND3.md). Run it from the repository root.

Steps, in order: build e2e-runsc e2e-runc browser quota-sweep s3 contract bench p4-sweep p9.
Each step logs to the output directory (default docs/rewrite/evidence/round3/<UTC timestamp>) and records its exit status
in summary.tsv. A failed step does not stop the next one. The preflight always runs, and it stops the run when the
host's clocksource is not tsc (unless --allow-non-tsc), runsc is not registered, or dev stack resources are left over.
contract runs only with --daiv-dir. p1 and p4-ab run only when named with --only. p1 is P1 alone on runsc, to
re-run the file operations without the rest of bench. p4-ab is the A/B of the egress download throughput against the
pre-1.0 build (a temporary worktree with its own images and compose project) on runsc and runc: it
writes p4-ab.tsv and fails when a ratio is below 0.9.
EOF
}

STEPS=(build e2e-runsc e2e-runc browser quota-sweep s3 contract bench p4-sweep p9)
DAIV_DIR=""
OUT=""
ALLOW_NON_TSC=0
ONLY=()
SKIP=()
P1_IMAGES=(python:3.14-slim-trixie alpine:latest)
BROWSER_REPEATS=3
QUOTAS=(2 3 4)
P4_QUOTAS=(0 3 4)
DJANGO_SHA=a2f8a4a6f9ac094edde937e56a3ecbd112ee448c

while [ $# -gt 0 ]; do
	case "$1" in
	--daiv-dir) DAIV_DIR=$2; shift 2 ;;
	--out) OUT=$2; shift 2 ;;
	--allow-non-tsc) ALLOW_NON_TSC=1; shift ;;
	--only) ONLY+=("$2"); shift 2 ;;
	--skip) SKIP+=("$2"); shift 2 ;;
	-h | --help) usage; exit 0 ;;
	*) echo "round3: unknown argument $1" >&2; usage >&2; exit 2 ;;
	esac
done

cd "$(git rev-parse --show-toplevel)" || exit 2
# shellcheck source=bench/premove.sh
. bench/premove.sh
OUT=${OUT:-docs/rewrite/evidence/round3/$(date -u +%Y%m%dT%H%M%SZ)}
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
SUMMARY=$OUT/summary.tsv

log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*" | tee -a "$OUT/round3.log"; }

wanted() {
	local s
	if [ ${#ONLY[@]} -gt 0 ]; then
		for s in "${ONLY[@]}"; do [ "$s" = "$1" ] && return 0; done
		return 1
	fi
	[[ " ${STEPS[*]} " == *" $1 "* ]] || return 1
	for s in "${SKIP[@]}"; do [ "$s" = "$1" ] && return 1; done
	return 0
}

step() {
	local name=$1 started rc
	shift
	if ! wanted "$name" || { [ "$name" = contract ] && [ -z "$DAIV_DIR" ]; }; then
		printf '%s\tskipped\t0\n' "$name" >>"$SUMMARY"
		return
	fi
	log "step $name: start"
	started=$(date +%s)
	"$@" >"$OUT/$name.log" 2>&1
	rc=$?
	printf '%s\t%s\t%s\n' "$name" "$rc" "$(($(date +%s) - started))" >>"$SUMMARY"
	log "step $name: exit $rc"
}

down() { make down >/dev/null 2>&1 || true; }

up() { make up; }

collect_logs() {
	local dir=$OUT/$1 svc id f
	mkdir -p "$dir"
	for svc in node-a node-b router-1 router-2; do
		id=$(docker ps -aqf "label=com.docker.compose.service=$svc" | head -1)
		[ -n "$id" ] && docker logs "$id" >"$dir/$svc.log" 2>&1
	done
	for f in "$dir"/node-*.log "$dir"/router-*.log; do
		[ -f "$f" ] || continue
		printf '%s lines=%s api_key=%s node_key=%s s2_canary=%s bearer_r=%s lines_without_time_level=%s\n' \
			"$(basename "$f")" "$(grep -c '' "$f")" \
			"$(grep -c -F -f .secrets/api-key "$f")" "$(grep -c -F -f .secrets/node-api-key "$f")" \
			"$(grep -c 'S2-CANARY-' "$f")" "$(grep -c 'Bearer R-' "$f")" "$(grep -vc 'time=.*level=' "$f")"
	done >"$dir/log-greps.txt"
	[ -f "$dir/node-a.log" ] && gzip -9f "$dir/node-a.log"
	return 0
}

keep_bench() {
	local log=$1 dest=$OUT/$2 src f
	src=$(sed -n 's/^summary: \(.*\)\/summary.json .*/\1/p' "$log" | tail -1)
	[ -n "$src" ] || return 1
	mkdir -p "$dest"
	echo "$src" >"$dest/results-dir.txt"
	for f in summary.json environment.json devstack.json p1.json p4.json p4-poc.json p4-today.json; do
		[ -f "$src/$f" ] && cp "$src/$f" "$dest/"
	done
	grep -q 'ok=True' "$log"
}

preflight() {
	local cs leftovers
	cs=$(cat /sys/devices/system/clocksource/clocksource0/current_clocksource)
	{
		echo "started_at=$(date -u +%FT%TZ)"
		echo "git_head=$(git rev-parse HEAD) dirty=$(git status --porcelain --untracked-files=no | grep -c .)"
		echo "kernel=$(uname -r)"
		echo "os=$(. /etc/os-release && echo "$PRETTY_NAME")"
		echo "cpu=$(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | sed 's/^ //')"
		echo "cpus=$(nproc)"
		echo "mem_total=$(grep MemTotal /proc/meminfo | awk '{print $2 " kB"}')"
		echo "tsc_flags=$(grep -m1 -o -w 'constant_tsc\|nonstop_tsc' /proc/cpuinfo | sort -u | tr '\n' ' ')"
		echo "clocksource=$cs"
		echo "clocksources_available=$(cat /sys/devices/system/clocksource/clocksource0/available_clocksource)"
		echo "docker=$(docker version --format '{{.Server.Version}}')"
		echo "runsc_runtime=$(docker info --format '{{with index .Runtimes "runsc"}}{{.Path}} {{json .Args}}{{end}}')"
		echo "runsc=$(runsc --version 2>/dev/null | head -1 || echo 'not on PATH')"
	} >"$OUT/environment.txt"
	tee -a "$OUT/round3.log" <"$OUT/environment.txt"
	if [ "$cs" != tsc ] && [ $ALLOW_NON_TSC = 0 ]; then
		log "preflight: clocksource is $cs, not tsc; round 3 needs a tsc host (--allow-non-tsc to run anyway)"
		exit 1
	fi
	if ! docker info --format '{{json .Runtimes}}' | grep -q '"runsc"'; then
		log "preflight: Docker has no runtime named runsc"
		exit 1
	fi
	leftovers=$(docker ps -aq --filter label=daiv.sandbox.kind)
	if [ -n "$leftovers" ]; then
		log "preflight: dev stack containers are left over; run make down first"
		exit 1
	fi
	if [ "$(nproc)" -lt 4 ]; then
		log "preflight: S3's A/B pins sessions to CPUs 0-3 and needs at least 4 CPUs"
		exit 1
	fi
	local tarball=bench/.cache/django-django-$DJANGO_SHA.tar.gz
	if [ ! -f "$tarball" ]; then
		mkdir -p bench/.cache
		curl -fsSL -o "$tarball" "https://codeload.github.com/django/django/tar.gz/$DJANGO_SHA" || {
			log "preflight: cannot fetch the Django archive"
			exit 1
		}
	fi
	log "preflight: ok"
}

run_build() {
	make bench-images check-images
}

run_e2e() {
	local rt=$1 soak=$2 rc
	DAIV_SANDBOX_RUNTIME=$rt up || { down; return 1; }
	E2E_SOAK=$soak DAIV_SANDBOX_RUNTIME=$rt make e2e
	rc=$?
	make smoke || rc=1
	collect_logs "e2e-$rt"
	down
	return $rc
}

run_browser() {
	local i rc=0
	DAIV_SANDBOX_RUNTIME=runsc up || { down; return 1; }
	for i in $(seq 1 $BROWSER_REPEATS); do
		DAIV_SANDBOX_RUNTIME=runsc PYTEST_ADDOPTS=-s make e2e K=browser >"$OUT/browser-$i.log" 2>&1 || rc=1
		grep -oE 'B1[45] run[a-z]+: .*|[0-9]+ (passed|failed).*' "$OUT/browser-$i.log" | tail -3
	done
	collect_logs browser
	down
	DAIV_SANDBOX_RUNTIME=runc up || { down; return 1; }
	DAIV_SANDBOX_RUNTIME=runc PYTEST_ADDOPTS=-s make e2e K="b14 or b15" >"$OUT/browser-runc.log" 2>&1 || rc=1
	grep -oE 'B1[45] run[a-z]+: .*|[0-9]+ (passed|failed).*' "$OUT/browser-runc.log" | tail -3
	down
	return $rc
}

run_quota_sweep() {
	local c rc=0
	for c in "${QUOTAS[@]}"; do
		DAIV_SANDBOX_DEFAULT_CPUS=$c up || { rc=1; down; continue; }
		DAIV_SANDBOX_DEFAULT_CPUS=$c PYTEST_ADDOPTS=-s make e2e \
			K="default-quota and (s5_fork_bomb or s7_egress_flood)" >"$OUT/quota-$c.log" 2>&1 || rc=1
		grep -E 'S5 cpus=|flood |passed|failed' "$OUT/quota-$c.log" | tail -8
		down
	done
	return $rc
}

run_s3() {
	local rc=0
	up || { down; return 1; }
	uv run --all-extras python bench/s3_ab.py --rounds 20 --cpuset 0-3 --label fixed \
		--out "$OUT/s3-production.jsonl" || rc=1
	DAIV_SANDBOX_LINK_KEEPALIVE_SECONDS=4 DAIV_SANDBOX_LINK_WRITE_TIMEOUT_SECONDS=4 make recreate-node-a || rc=1
	uv run --all-extras python bench/s3_ab.py --rounds 10 --cpuset 0-3 --label fixed \
		--out "$OUT/s3-amplified.jsonl" || rc=1
	tail -1 "$OUT/s3-production.jsonl" "$OUT/s3-amplified.jsonl"
	collect_logs s3
	down
	return $rc
}

run_contract() {
	local rc before after
	before=$(git -C "$DAIV_DIR" status --porcelain)
	up || { down; return 1; }
	make contract DAIV_DIR="$DAIV_DIR"
	rc=$?
	down
	after=$(git -C "$DAIV_DIR" status --porcelain)
	[ "$before" = "$after" ] || { echo "the DAIV checkout changed"; rc=1; }
	return $rc
}

run_bench() {
	local rt rc=0
	for rt in runsc runc; do
		uv run python bench/run_all.py --runtime $rt --p1-images "${P1_IMAGES[@]}" --no-build \
			>"$OUT/bench-$rt.log" 2>&1
		keep_bench "$OUT/bench-$rt.log" "bench/$rt" || rc=1
	done
	return $rc
}

run_p1() {
	uv run python bench/run_all.py --runtime runsc --only P1 --p1-images "${P1_IMAGES[@]}" --no-build \
		>"$OUT/bench-runsc-p1.log" 2>&1
	keep_bench "$OUT/bench-runsc-p1.log" "bench/runsc-p1"
}

P4_AB_ROUNDS=5

p4_ab_rounds() {
	local r rc=0
	for r in $(seq 1 $P4_AB_ROUNDS); do
		uv run python bench/p4_egress.py --target poc --round "$r" --iterations 1 --internet-iterations 0 \
			--results-dir "$1" || rc=1
	done
	return $rc
}

run_p4_ab() {
	local dir=$OUT/p4-ab old rt runs=()
	old=$(mktemp -d "${TMPDIR:-/tmp}/premove.XXXXXX") || return 1
	(
		trap 'down; premove_remove "$old"' EXIT
		trap 'exit 143' INT TERM
		down
		make images || exit 1
		premove_prepare "$old" || exit 1
		premove_images "$old" || exit 1
		for rt in runsc runc; do
			if DAIV_SANDBOX_RUNTIME=$rt up; then p4_ab_rounds "$dir/$rt-new"; fi
			down
			if premove_up "$old" "$rt"; then p4_ab_rounds "$dir/$rt-old"; fi
			premove_down "$old"
			runs+=(--run "$rt" "$dir/$rt-new" "$dir/$rt-old")
		done
		uv run python bench/p4_ab.py --out "$OUT/p4-ab.tsv" "${runs[@]}"
	)
}

run_p4_sweep() {
	local c rc=0
	for c in "${P4_QUOTAS[@]}"; do
		DAIV_SANDBOX_DEFAULT_CPUS=$c uv run python bench/run_all.py --runtime runsc --only P4 --no-build \
			>"$OUT/bench-runsc-p4-cpus$c.log" 2>&1
		keep_bench "$OUT/bench-runsc-p4-cpus$c.log" "bench/runsc-p4-cpus$c" || rc=1
	done
	return $rc
}

run_p9() {
	local rt dir rc=0
	for rt in runsc runc; do
		dir=bench/results/round3-p9-$rt-$(date -u +%Y%m%dT%H%M%SZ)
		DAIV_SANDBOX_RUNTIME=$rt up || { rc=1; down; continue; }
		uv run --all-extras python bench/baseline.py start --runtime $rt --results-dir "$dir" || rc=1
		uv run --all-extras --with websockets python bench/p9_browser.py --runtime $rt --rounds 5 \
			--results-dir "$dir" >"$OUT/p9-$rt.log" 2>&1 || rc=1
		uv run --all-extras python bench/baseline.py stop --results-dir "$dir" || rc=1
		down
		[ -f "$dir/p9.json" ] && cp "$dir/p9.json" "$OUT/p9-$rt.json"
	done
	return $rc
}

printf 'step\texit\tseconds\n' >"$SUMMARY"
log "round3: output in $OUT"
preflight
down
step build run_build
step e2e-runsc run_e2e runsc 1
step e2e-runc run_e2e runc ""
step browser run_browser
step quota-sweep run_quota_sweep
step s3 run_s3
step contract run_contract
step bench run_bench
step p1 run_p1
step p4-ab run_p4_ab
step p4-sweep run_p4_sweep
step p9 run_p9
down
leftovers=$(docker ps -aq --filter label=daiv.sandbox.kind | wc -l)
log "round3: done; dev stack containers left: $leftovers"
column -t -s $'\t' "$SUMMARY" | tee -a "$OUT/round3.log"
