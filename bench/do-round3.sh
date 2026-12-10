#!/usr/bin/env bash
set -euo pipefail

usage() {
	cat <<'EOF'
Usage: bench/do-round3.sh COMMAND [ARGS]

Runs round 3 (docs/rewrite/ROUND3.md) on a throwaway DigitalOcean droplet. Needs doctl, authenticated with `doctl auth init`.

  sizes           the CPU-Optimized sizes and their prices
  create          create the droplet, and a timer that deletes it after GUARD_HOURS
  setup           wait for the droplet's setup, copy this commit (and DAIV's), print the host's clock and CPU
  run [ARGS]      start bench/round3.sh in tmux on the droplet, passing ARGS (for example --only p4-ab)
  status          the run's timeline and summary so far
  fetch           copy the evidence to docs/rewrite/evidence/round3/
  ssh [CMD]       a shell, or a command, on the droplet
  destroy [--force]
                  fetch the evidence, delete the droplet and the timer, and check nothing is left;
                  --force deletes even when the fetch fails

DigitalOcean requires an SSH key of the account (DO_SSH_KEYS, default the first); it lands on root, whose login is
off. The droplet is reached as bench with a key made for it.

Environment: DO_REGION (fra1), DO_SIZE (c-8), DO_IMAGE (rockylinux-9-x64), GUARD_HOURS (12),
RUNSC_RELEASE (20261130.0, this host's), DAIV_DIR (a DAIV checkout whose HEAD is on GitHub, for the contract suite).
EOF
}

TAG=daiv-sandbox-round3
DO_REGION=${DO_REGION:-fra1}
DO_SIZE=${DO_SIZE:-c-8}
DO_IMAGE=${DO_IMAGE:-rockylinux-9-x64}
GUARD_HOURS=${GUARD_HOURS:-12}
RUNSC_RELEASE=${RUNSC_RELEASE:-20261130.0}
DAIV_DIR=${DAIV_DIR:-}
STATE=${XDG_STATE_HOME:-$HOME/.local/state}/$TAG
KEY=$STATE/id_ed25519
SCRIPT=$(realpath "$0")
ROOT=$(git -C "$(dirname "$SCRIPT")" rev-parse --show-toplevel)
REMOTE_EVIDENCE=daiv-sandbox/docs/rewrite/evidence/round3

die() { echo "do-round3: $*" >&2; exit 1; }

ip() { [ -s "$STATE/ip" ] || die "no droplet recorded; run create"; cat "$STATE/ip"; }

remote() {
	ssh -i "$KEY" -o UserKnownHostsFile="$STATE/known_hosts" -o StrictHostKeyChecking=accept-new \
		-o ConnectTimeout=10 -o ServerAliveInterval=30 -o ForwardX11=no "bench@$(ip)" "$@"
}

droplets() { doctl compute droplet list --tag-name "$TAG" --format ID --no-header; }

user_data() {
	cat <<EOF
#!/bin/bash
set -euxo pipefail
useradd -m -s /bin/bash bench
install -d -m 700 -o bench -g bench /home/bench/.ssh
echo '$(cat "$KEY.pub")' >/home/bench/.ssh/authorized_keys
chown bench:bench /home/bench/.ssh/authorized_keys
chmod 600 /home/bench/.ssh/authorized_keys
if command -v restorecon >/dev/null; then restorecon -R /home/bench/.ssh; fi
echo 'bench ALL=(ALL) NOPASSWD:ALL' >/etc/sudoers.d/bench
printf 'PasswordAuthentication no\nPermitRootLogin no\n' >/etc/ssh/sshd_config.d/00-round3.conf
systemctl reload sshd || systemctl reload ssh
if command -v dnf >/dev/null; then
	dnf -y install dnf-plugins-core git make tmux jq rsync tar bzip2
	dnf config-manager --add-repo https://download.docker.com/linux/centos/docker-ce.repo
	dnf -y install docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
else
	export DEBIAN_FRONTEND=noninteractive
	apt-get update
	apt-get install -y ca-certificates curl git make tmux jq rsync bzip2
	install -m 0755 -d /etc/apt/keyrings
	curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
	echo "deb [signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu \$(. /etc/os-release && echo \$VERSION_CODENAME) stable" >/etc/apt/sources.list.d/docker.list
	apt-get update
	apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
fi
cd /tmp
curl -fsSLO "https://storage.googleapis.com/gvisor/releases/release/$RUNSC_RELEASE/\$(uname -m)/gvisor.tar.bz2"
curl -fsSLO "https://storage.googleapis.com/gvisor/releases/release/$RUNSC_RELEASE/\$(uname -m)/gvisor.tar.bz2.sha512"
sha512sum -c gvisor.tar.bz2.sha512
mkdir gvisor
tar -xjf gvisor.tar.bz2 -C gvisor
install -m 0755 gvisor/runsc /usr/bin/runsc
if [ -e gvisor/containerd-shim-runsc-v1 ]; then install -m 0755 gvisor/containerd-shim-runsc-v1 /usr/bin/; fi
if [ -d gvisor/gvisor-bin ]; then install -d -m 0755 /usr/bin/gvisor-bin && install -m 0755 gvisor/gvisor-bin/* /usr/bin/gvisor-bin/; fi
if command -v restorecon >/dev/null; then restorecon -R /usr/bin/runsc /usr/bin/gvisor-bin; fi
/usr/bin/runsc --version
mkdir -p /etc/docker
echo '{"runtimes": {"runsc": {"path": "/usr/bin/runsc", "runtimeArgs": ["--overlay2=none", "--file-access=shared"]}}}' >/etc/docker/daemon.json
systemctl enable --now docker
docker run --rm --runtime runsc alpine true
usermod -aG docker bench
su - bench -c 'curl -LsSf https://astral.sh/uv/install.sh | sh'
touch /var/lib/round3-ready
EOF
}

cmd_sizes() {
	doctl compute size list --output json |
		jq -r --arg r "$DO_REGION" '.[] | select(.slug | startswith("c-")) | select(.regions | index($r))
			| "\(.slug)\t\(.vcpus) vCPU\t\(.memory / 1024) GiB\t\(.disk) GB\t$\(.price_hourly)/h\t$\(.price_monthly)/month"'
}

cmd_create() {
	doctl account get >/dev/null || die "doctl is not authenticated; run doctl auth init"
	[ -z "$(droplets)" ] || die "a droplet tagged $TAG exists already"
	mkdir -p "$STATE" && chmod 700 "$STATE"
	rm -f "$KEY" "$KEY.pub" "$STATE/known_hosts" "$STATE/ip"
	ssh-keygen -q -t ed25519 -N '' -C "$TAG" -f "$KEY"
	local price
	price=$(doctl compute size list --output json | jq -r --arg s "$DO_SIZE" '.[] | select(.slug == $s) | .price_hourly')
	[ -n "$price" ] || die "no size $DO_SIZE"
	local keys=${DO_SSH_KEYS:-$(doctl compute ssh-key list --format ID --no-header | head -1)}
	[ -n "$keys" ] || die "the account has no SSH key, which DigitalOcean requires; import one or set DO_SSH_KEYS"
	echo "creating $DO_SIZE in $DO_REGION from $DO_IMAGE, \$$price/h"
	doctl compute droplet create "$TAG" --region "$DO_REGION" --size "$DO_SIZE" --image "$DO_IMAGE" \
		--tag-name "$TAG" --ssh-keys "$keys" --user-data "$(user_data)" --wait --format PublicIPv4 --no-header >"$STATE/ip"
	echo "droplet up at $(ip)"
	guard
}

guard() {
	local at
	at=$(date -d "+$GUARD_HOURS hours" '+%F %T')
	if systemd-run --user --quiet --unit "$TAG-guard" --on-calendar "$at" --setenv=PATH="$PATH" \
		--working-directory "$ROOT" "$SCRIPT" destroy --force; then
		echo "the droplet is deleted at $at unless destroyed before (systemctl --user list-timers $TAG-guard.timer)"
	else
		echo "WARNING: no deletion timer; destroy the droplet yourself" >&2
	fi
}

cmd_setup() {

	for _ in $(seq 60); do remote true 2>/dev/null && break; sleep 5; done
	remote true || die "no SSH to $(ip) after 5 minutes"
	remote 'sudo cloud-init status --wait >/dev/null; test -e /var/lib/round3-ready' ||
		{ remote 'sudo tail -n 40 /var/log/cloud-init-output.log'; die "the droplet's setup failed"; }
	[ -z "$(git -C "$ROOT" status --porcelain)" ] || echo "WARNING: uncommitted changes stay behind; only commits are copied" >&2
	local branch head
	branch=$(git -C "$ROOT" branch --show-current)
	head=$(git -C "$ROOT" rev-parse HEAD)
	git -C "$ROOT" bundle create "$STATE/sandbox.bundle" "$branch"
	scp -q -i "$KEY" -o UserKnownHostsFile="$STATE/known_hosts" "$STATE/sandbox.bundle" "bench@$(ip):sandbox.bundle"
	remote "if [ -d daiv-sandbox/.git ]; then git -C daiv-sandbox fetch -q ~/sandbox.bundle '$branch' && git -C daiv-sandbox checkout -q -B '$branch' FETCH_HEAD; else git clone -q -b '$branch' sandbox.bundle daiv-sandbox; fi && test \"\$(git -C daiv-sandbox rev-parse HEAD)\" = $head"
	remote 'cs=/sys/devices/system/clocksource/clocksource0
		echo "clocksource $(cat $cs/current_clocksource), available: $(cat $cs/available_clocksource)"
		echo "cpu $(nproc) x $(grep -m1 "model name" /proc/cpuinfo | cut -d: -f2-), kernel $(uname -r)"
		echo "kvm: $(test -e /dev/kvm && echo /dev/kvm || echo none), vmx/svm flags: $(grep -cwE "vmx|svm" /proc/cpuinfo)"
		docker info --format "docker {{.ServerVersion}}, runsc {{(index .Runtimes \"runsc\").Path}} {{(index .Runtimes \"runsc\").Args}}"'
	if [ -n "$DAIV_DIR" ]; then
		local url sha
		url=$(git -C "$DAIV_DIR" remote get-url origin | sed -E 's#^git@github.com:#https://github.com/#')
		sha=$(git -C "$DAIV_DIR" rev-parse HEAD)
		remote "rm -rf daiv && git clone -q '$url' daiv && git -C daiv checkout -q $sha && cd daiv && ~/.local/bin/uv sync -q" ||
			echo "WARNING: DAIV's checkout failed; round 3 runs without the contract suite" >&2
	fi
}

cmd_run() {
	local args="" a
	if remote 'test -d daiv/.venv'; then args="--daiv-dir \$HOME/daiv"; fi
	for a in "$@"; do args+=" $(printf '%q' "$a")"; done
	remote "tmux has-session -t round3 2>/dev/null && { echo 'round 3 is running already'; exit 1; }
		cd daiv-sandbox && tmux new -d -s round3 \"PATH=\$HOME/.local/bin:\$PATH bench/round3.sh $args 2>&1 | tee \$HOME/round3.out\""
	echo "round 3 started; follow it with: $0 status"
}

cmd_status() {
	remote "d=\$(ls -td $REMOTE_EVIDENCE/*/ 2>/dev/null | head -1)
		[ -n \"\$d\" ] || { tail -n 20 round3.out 2>/dev/null; exit 0; }
		tail -n 15 \"\$d/round3.log\"; echo; cat \"\$d/summary.tsv\" 2>/dev/null
		tmux has-session -t round3 2>/dev/null && echo 'still running' || echo 'finished'"
}

cmd_fetch() {
	mkdir -p "$ROOT/docs/rewrite/evidence/round3"
	rsync -az -e "ssh -i $KEY -o UserKnownHostsFile=$STATE/known_hosts -o ConnectTimeout=10" \
		"bench@$(ip):$REMOTE_EVIDENCE/" "$ROOT/docs/rewrite/evidence/round3/"
	echo "evidence in docs/rewrite/evidence/round3/"
}

cmd_destroy() {
	if [ -n "$(droplets)" ] && [ -s "$STATE/ip" ]; then
		cmd_fetch || [ "${1:-}" = --force ] || die "the fetch failed; destroy --force deletes the droplet anyway"
	fi
	doctl compute droplet delete --tag-name "$TAG" --force 2>/dev/null || true
	local left
	for _ in $(seq 30); do
		left=$(droplets) || die "doctl could not list the droplets; check with: doctl compute droplet list --tag-name $TAG"
		[ -z "$left" ] && break
		sleep 5
	done
	[ -z "$left" ] || die "droplets tagged $TAG are still listed: $(echo $left)"
	systemctl --user stop "$TAG-guard.timer" 2>/dev/null || true
	rm -f "$STATE/ip" "$STATE/known_hosts" "$STATE/sandbox.bundle" "$KEY" "$KEY.pub"
	echo "no droplet tagged $TAG is left"
}

case "${1:-}" in
sizes | create | setup | run | status | fetch | destroy) c=$1; shift; "cmd_$c" "$@" ;;
ssh) shift; remote "$@" ;;
-h | --help | "") usage ;;
*) usage >&2; exit 2 ;;
esac
