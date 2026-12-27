#!/bin/sh
# Exercise docker port publishing with a real firmware bundle, outside CI.
#   OGVM_FIRMWARE=/path/to/bundle.raucb test/e2e/access.sh
# Docker picks free loopback ports unless HTTPS_PORT and SSH_PORT are set.
set -eu

# As in the other tests, OGVM_FIRMWARE names the bundle on the host.
# Give the container just the mount, with no firmware or model settings.
: "${OGVM_FIRMWARE:?set OGVM_FIRMWARE to a firmware bundle}"
firmware=$(realpath -e "$OGVM_FIRMWARE")
set --
if [ -c /dev/kvm ]; then set -- --device /dev/kvm; fi

vm=$(docker create --name "${LAB:-ogvm-e2e-access}" "$@" \
	-e OGVM_ROOT_PASSWORD=TestAccess-2026 \
	-p "127.0.0.1:${HTTPS_PORT:-}:443" -p "127.0.0.1:${SSH_PORT:-}:22" \
	-v "$firmware:/firmware.raucb:ro" "${IMAGE:-ogvm:dev}")
trap 'docker rm -f "$vm" >/dev/null' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
docker start "$vm" >/dev/null
web=$(docker port "$vm" 443/tcp)
ssh=$(docker port "$vm" 22/tcp)

log() { printf '%s %s\n' "$(date +%T)" "$*" >&2; }
fail() {
	log "FAIL: $*"
	docker logs --tail 20 "$vm" >&2
	exit 1
}
wait_for() {
	end=$(($(date +%s) + $1)) what=$2
	shift 2
	log "waiting for $what"
	until "$@"; do
		[ "$(docker inspect -f '{{.State.Running}}' "$vm")" = true ] || fail "container stopped"
		[ "$(date +%s)" -lt "$end" ] || fail "timed out waiting for $what"
		sleep 3
	done
}
status() {
	snap=$(docker exec "$vm" ogvm show --json 2>/dev/null) || return 1
	if printf '%s' "$snap" | jq -e '.provisioning_state == "failed"' >/dev/null; then
		fail "provisioning failed"
	fi
	printf '%s' "$snap" | jq -e "$1" >/dev/null
}
provisioned() {
	status '.provisioning_state == "complete"' && return 0
	# Docker can accept TCP connections even with no listener in the container.
	# Check for LISTEN (0A) on ports 443 (01BB) and 22 (0016) inside it.
	sockets=$(docker exec "$vm" sh -c 'cat /proc/net/tcp*') || fail "cannot read TCP sockets"
	if printf '%s\n' "$sockets" | awk '$4 == "0A" && $2 ~ /:(01BB|0016)$/ { found=1 } END { exit !found }'; then
		# Provisioning may have finished between reading status and the sockets.
		status '.provisioning_state == "complete"' || fail "listening before provisioning finished"
		return 0
	fi
	return 1
}
https() {
	code=$(curl --noproxy '*' -ks --max-time 10 -o /dev/null -w '%{http_code}' "https://$web/") || return 1
	[ "$code" = 200 ]
}
guest() {
	timeout 40 sshpass -p TestAccess-2026 ssh -n -F /dev/null -p "${ssh##*:}" \
		-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=QUIET \
		-o ConnectTimeout=10 -o NumberOfPasswordPrompts=1 -o PubkeyAuthentication=no root@127.0.0.1 "$@"
}
check_access() {
	wait_for 300 "the web GUI on $web" https
	wait_for 300 "an SSH login on $ssh" guest true
}

wait_for 300 "first boot" status '.state == "running" and .provisioning_state == "in_progress"'
printf '%s' "$snap" | jq -e '.access == null and .ports[-1].held and (.ports[-1].carrier | not)' >/dev/null ||
	fail "private link not held"
wait_for 1200 "provisioning with neither port open" provisioned
ready='.state == "running" and .provisioning_state == "complete" and
	.access.via == .ports[-1].name and .access.https == 443 and .access.ssh == 22'
wait_for 60 "forwarding" status "$ready"
check_access
boots=$(printf '%s' "$snap" | jq -er .boots)
guest 'nohup sh -c "sleep 2; reboot" >/dev/null 2>&1 &'
wait_for 1200 "the guest to reboot" status ".boots > $boots and $ready"
check_access
log PASS
