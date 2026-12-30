#!/bin/sh
# End-to-end test of a startup config (OGVM_STARTUP_CONFIG) in containerlab,
# with real firmware: og1, an OM2248-10G (or, with a CM81xx bundle, a
# CM8148-10G), with Linux peers on net1 and net3.
#
#   OGVM_FIRMWARE=/path/to/OM22xx-....raucb test/e2e/startup-config.sh
#
# The startup config is examples/containerlab/startup-config.cfg, with the
# bundle's version and the model in its header: it changes root's password,
# adds a user, gives net1 a static address and turns LLDP on. The test kills
# the container during USB setup, then checks that the next boot starts
# over on a fresh disk; reads back each setting over SSH; and checks that a
# restarted container and one recreated with a changed startup config do
# not apply it again. A second VM gets a startup
# config that the firmware refuses. Only a new VM gets the fixed config.
# It needs Docker, containerlab, sudo (for
# containerlab), jq, /dev/kvm for an OM2200, and the image IMAGE (default
# ogvm:dev, from make image). The lab is LAB (default ogvm-e2e-startup); it
# is destroyed at the end unless KEEP=1. CPUS (default 4) speeds up a
# CM8100's emulated boots. VERSION overrides the firmware version, which is
# otherwise taken from the bundle's file name.
set -eu

: "${OGVM_FIRMWARE:?set OGVM_FIRMWARE to a firmware bundle}"
IMAGE=${IMAGE:-ogvm:dev}
LAB=${LAB:-ogvm-e2e-startup}
here=$(cd "$(dirname "$0")" && pwd)
# Tagged by its Dockerfile, so runs of other versions never swap it.
PEER_IMAGE=ogvm-e2e-peer:$(sha256sum <"$here/peer/Dockerfile" | cut -c1-12)
firmware=$(realpath "$OGVM_FIRMWARE")
VERSION=${VERSION:-$(basename "$firmware" | sed -n 's/^[^-]*-\([0-9]*\.[0-9]*\.[0-9]*\)-.*/\1/p')}
[ -n "$VERSION" ] || { echo "cannot tell the firmware version from $firmware: set VERSION" >&2; exit 1; }
case $(basename "$firmware") in
CM81*)
	MODEL=CM8148-10G DEVICES=/dev/net/tun LIMIT=2400 CPUS=${CPUS:-4}
	;;
*)
	MODEL=OM2248-10G DEVICES=/dev/kvm,/dev/net/tun LIMIT=1200 CPUS=${CPUS:-4}
	;;
esac

# Messages go to fd 3, the original stderr, even from a command whose
# output wait_for discards.
exec 3>&2
log() { printf '%s %s\n' "$(date +%T)" "$*" >&3; }
fail() {
	log "FAIL: $*"
	docker logs "clab-$LAB-og1" 2>&1 | tail -20 >&3 || true
	exit 1
}
# teardown: destroy the lab, if deployed, and make sure its containers are
# gone.
teardown() {
	[ -f "$work/lab.clab.yml" ] || return 0
	sudo containerlab destroy -t "$work/lab.clab.yml" --cleanup >/dev/null 2>&1 || return 1
	! docker ps -aq --filter "label=containerlab=$LAB" | grep -q .
}
cleanup() {
	if [ "${KEEP:-}" = 1 ]; then
		log "keeping the lab: sudo containerlab destroy -t $work/lab.clab.yml --cleanup"
		return
	fi
	if ! teardown; then
		log "FAIL: could not destroy the lab: sudo containerlab destroy -t $work/lab.clab.yml --cleanup"
		exit 1
	fi
	sudo rm -rf "$work"
}
# Never touch a lab this run did not create.
if docker ps -aq --filter "label=containerlab=$LAB" | grep -q .; then
	log "a lab named $LAB exists already: destroy it, or set LAB to another name"
	exit 1
fi
work=$(mktemp -d)
trap cleanup EXIT
# A signal ends the run through the same cleanup.
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# wait_for SECONDS DESCRIPTION COMMAND...: retry COMMAND until it succeeds.
wait_for() {
	limit=$1 what=$2
	shift 2
	log "waiting for $what"
	end=$(($(date +%s) + limit))
	until "$@" >/dev/null 2>&1; do
		[ "$(date +%s)" -lt "$end" ] || fail "timed out waiting for $what"
		sleep 3
	done
}
node() { name=$1; shift; docker exec "clab-$LAB-$name" "$@"; }
logged() { docker logs "clab-$LAB-og1" 2>&1 | grep -qF "$1"; }
# run_log [SINCE]: og1's log (since SINCE), which must show a boot.
run_log() {
	out=$(docker logs ${1:+--since "$1"} "clab-$LAB-og1" 2>&1) || fail "cannot read og1's log"
	printf '%s\n' "$out" | grep -q '^ogvm: booting ' || fail "og1's log shows no boot"
	printf '%s\n' "$out"
}
# provisioned_again [SINCE]: whether og1's log (since SINCE) shows
# provisioning.
provisioned_again() {
	out=$(run_log "$@") || exit 1
	printf '%s\n' "$out" | grep -q "first boot:"
}
identity() { node og1 ogvm show | sed -n 's/^Instance *//p'; }
# status_json: og1's status snapshot, read from its VM directory, which
# outlives its container.
status_json() { sudo cat "$work/clab-$LAB/og1/data/status.json" 2>/dev/null; }
# status JQ [RUN]: whether og1's status snapshot satisfies the jq predicate
# JQ; one that is fatal (of a run other than RUN) fails the test.
status() {
	snap=$(status_json) || return 1
	fatal "$snap" "${2:-}"
	printf '%s' "$snap" | jq -e "$1" >/dev/null
}
# field JQ: the value of jq filter JQ in og1's status snapshot.
field() { status_json | jq -r "$1"; }
# stale: the jq predicate for a status snapshot three heartbeats old, as a
# killed runner leaves it.
stale='((.heartbeat_seconds // 0) > 0 and now - (.updated | sub("\\.[0-9]+"; "") | fromdateiso8601) > 3 * .heartbeat_seconds)'
# fatal SNAPSHOT [RUN]: fail the test at once if og1's status SNAPSHOT, of
# a run other than RUN, shows that run over or its provisioning failed, or
# is stale.
fatal() {
	if printf '%s' "$1" | jq -e --arg old "${2:-}" '(.run_id // "") != $old and (.state == "failed" or .state == "stopped" or .provisioning_state == "failed" or '"$stale"')' >/dev/null 2>&1; then
		fail "og1's run is over, or its provisioning failed, or its status is stale: $(printf '%s' "$1" | jq -c '{state, updated, error, provisioning}')"
	fi
}
# provisioned [RUN]: whether og1's first-boot provisioning is complete, in
# a run other than RUN (if given); a failure, or a run that is over, fails
# the test at once.
provisioned() {
	status_json >"$work/status" || return 1
	jq -e --arg old "${1:-}" '(.run_id // "") != "" and .run_id != $old' "$work/status" >/dev/null || return 1
	fatal "$(cat "$work/status")"
	jq -e '.provisioning_state == "complete"' "$work/status" >/dev/null
}

same_vm() {
	now=$(identity)
	if [ -z "$now" ] || [ "$now" != "$id" ]; then fail "og1 is now instance '$now', not $id: $1"; fi
}
# as USER PASSWORD COMMAND: run COMMAND on the Opengear as USER over SSH from
# peer3, to net3. It gives up after two minutes.
as() {
	user=$1 password=$2
	shift 2
	timeout 120 docker exec "clab-$LAB-peer3" sshpass -p "$password" ssh -o StrictHostKeyChecking=no \
		-o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=10 \
		-o PubkeyAuthentication=no "$user@10.0.1.2" "$@"
}
guest() { as root LabRoot-2026 "$@"; }
lldp_on() { guest 'ogcli get services/lldp' | grep -q 'enabled=true'; }
# net3_settled: net3 has its address and the gateway's route. (The firmware
# settles net3 for a minute or so after its carrier comes up, and SSH may
# briefly stop answering meanwhile.)
net3_settled() {
	guest 'ip -4 addr show dev net3' | grep -q 'inet 10.0.1.2/30' &&
		guest 'ip -4 route show default' | grep -q 'via 10.0.1.1 dev net3'
}
operator_logs_in() { as operator Operator-2026 true; }
# net1_address_once: net1's static address from the startup config is
# there, once. (Emulated, the firmware may still be applying connections
# minutes after it answers SSH.)
net1_address_once() { [ "$(guest 'ogcli get conns' | grep -c 'address="10.1.1.2"')" = 1 ]; }
console_shows() {
	(printf '\r' && sleep 5) | docker run --rm -i -v "$work/clab-$LAB/consoles/og1:/console" "$PEER_IMAGE" \
		socat -t 1 - UNIX-CONNECT:/console/console.sock | grep -q "$1"
}

docker build -q -t "$PEER_IMAGE" "$here/peer" >/dev/null
# The example, for this model and firmware.
sed -e "s/^VERSION=.*/VERSION=\"$VERSION\"/" -e "s/^SKU=.*/SKU=\"$MODEL\"/" \
	"$here/../../examples/containerlab/startup-config.cfg" >"$work/good.cfg"
cp "$work/good.cfg" "$work/startup.cfg"
sum=$(sha256sum <"$work/good.cfg" | cut -c1-64)
cat >"$work/lab.clab.yml" <<YAML
name: $LAB
topology:
  nodes:
    og1:
      kind: linux
      image: $IMAGE
      restart-policy: "no"
      devices: [$DEVICES]
      cap-add: [NET_ADMIN]
      binds:
        - $firmware:/firmware.raucb:ro
        - $work/startup.cfg:/startup.cfg:ro
        - __clabNodeDir__/data:/data
        - __clabDir__/consoles:/consoles
      env:
        OGVM_MODEL: $MODEL
        OGVM_FIRMWARE: /firmware.raucb
        OGVM_CPUS: "$CPUS"
        OGVM_MEMORY: "3072"
        OGVM_ROOT_PASSWORD: TestStartup-2026
        OGVM_HOSTNAME: og1
        OGVM_NET3_ADDR: 10.0.1.2/30
        OGVM_NET3_GATEWAY: 10.0.1.1
        OGVM_STARTUP_CONFIG: /startup.cfg
    peer1:
      kind: linux
      image: $PEER_IMAGE
      exec: ["ip addr add 10.1.1.1/24 dev eth1"]
    peer3:
      kind: linux
      image: $PEER_IMAGE
      exec: ["ip addr add 10.0.1.1/30 dev eth1"]
  links:
    - endpoints: ["og1:net1", "peer1:eth1"]
    - endpoints: ["og1:net3", "peer3:eth1"]
YAML
mkdir -p "$work/clab-$LAB/og1/data" "$work/clab-$LAB/consoles"
deploy() { (cd "$work" && sudo containerlab deploy -t lab.clab.yml >/dev/null); }
destroy() { (cd "$work" && sudo containerlab destroy -t lab.clab.yml >/dev/null); }
log "deploying $LAB in $work: a $MODEL, firmware $VERSION"
deploy

log "USB setup interrupted by a killed container"
wait_for "$LIMIT" "the start of USB setup" logged "the Opengear is running the USB setup script"
id=$(identity)
docker kill "clab-$LAB-og1" >/dev/null
# SIGKILL leaves the run's last snapshot.
killed=$(field .run_id)
status '.provisioning_state == "in_progress"' || fail "missed the interruption"
destroy
deploy
wait_for "$LIMIT" "first-boot provisioning" provisioned "$killed"
status '(.startup_config_partial // false) | not' || fail "the startup config is reported partly applied"
same_vm "after the interruption"
logged "starting again on a fresh disk" || fail "did not repeat the interrupted setup"
logged "provisioning complete: root password set, net3 10.0.1.2/30 via 10.0.1.1, hostname og1, startup config applied (sha256 $sum)" ||
	fail "provisioning did not report the startup config applied"

log "the startup config's settings"
wait_for 300 "SSH to net3 as root, with the startup config's password" guest true
wait_for 300 "net3 to settle, with OGVM_NET3_ADDR and its gateway" net3_settled
# sshpass exits 5 for a refused password, not for a failed connection.
refused=0
as root TestStartup-2026 true 2>/dev/null || refused=$?
[ "$refused" = 5 ] || fail "the startup config did not replace OGVM_ROOT_PASSWORD (sshpass exited $refused)"
wait_for 120 "the startup config's user to log in" operator_logs_in
wait_for 600 "LLDP on" lldp_on
wait_for 600 "net1's static address, once" net1_address_once
wait_for 120 "ping to net1's address from the startup config" node peer1 ping -c1 -W2 10.1.1.2
node og1 ogvm show | grep -q "startup config applied (sha256 $sum)" || fail "ogvm show does not report the startup config"

log "a restarted container"
run=$(field .run_id)
docker stop "clab-$LAB-og1" >/dev/null
since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
docker start "clab-$LAB-og1" >/dev/null
wait_for "$LIMIT" "the restarted run" provisioned "$run"
wait_for "$LIMIT" "the login prompt after the restart" console_shows 'og1 login:'
same_vm "after the restart"
if provisioned_again "$since"; then fail "the restarted container provisioned again"; fi

log "a container recreated with a changed startup config"
printf '# changed\n' >>"$work/startup.cfg"
destroy
deploy
wait_for "$LIMIT" "SSH after recreating the container" guest true
same_vm "after recreating the container"
logged "note: OGVM_STARTUP_CONFIG is ignored: first-boot provisioning was already done and applied the startup config sha256 $sum" ||
	fail "the changed startup config was not noted as ignored"
if provisioned_again; then fail "the recreated container provisioned again"; fi
wait_for 600 "net1's static address, once, after recreating" net1_address_once

log "a startup config the firmware refuses, then fixed"
sudo containerlab destroy -t "$work/lab.clab.yml" --cleanup >/dev/null
mkdir -p "$work/clab-$LAB/og1/data" "$work/clab-$LAB/consoles"
# Without its quotes, the firmware's error repeats root's password hash.
hash=$(sed -n 's/^  users\[0\]\.hashed_password="\(.*\)"/\1/p' "$work/good.cfg")
sed 's/^\(  users\[0\]\.hashed_password=\)"\(.*\)"/\1\2/' "$work/good.cfg" >"$work/startup.cfg"
deploy
# refusal: the provisioning failure a refused startup config makes, in a
# run that is not over.
refusal() {
	snap=$(status_json) || return 1
	printf '%s' "$snap" | jq -e --arg old "${1:-}" '.run_id != $old' >/dev/null || return 1
	if printf '%s' "$snap" | jq -e '.state == "failed" or .state == "stopped" or '"$stale" >/dev/null; then
		fail "og1's run is over, or its status is stale: $(printf '%s' "$snap" | jq -c '{state, updated, error, provisioning}')"
	fi
	printf '%s' "$snap" | jq -e '.state == "running" and .provisioning_state == "failed"' >/dev/null
}
wait_for "$LIMIT" "the refusal" refusal
logged "provisioning failed: applying the startup config: " || fail "the failure was not the firmware's refusal"
# recorded TEXT: whether og1's log, status, metadata or serial log has TEXT.
recorded() {
	logged "$1" || sudo grep -rqF --include='*.json' --include='*.log' -- "$1" "$work/clab-$LAB/og1/data"
}
recorded "; see ogcli help users" || fail "the reason does not say where to look"
if recorded "$(printf %s "$hash" | tail -c 8)"; then fail "ogvm recorded the password hash"; fi
node og1 ogvm show | grep -q "^Provisioning *failed: .*create a new VM" || fail "ogvm show does not report failure"
# On an OM2200, firmware 25.11.9 keeps the hostname it had at boot, the
# factory one, in the console's prompt until someone signs out there.
wait_for 120 "the login prompt on the console" console_shows '\(og1\|om2248-10g\) login:'
id=$(identity) refused=$(field .run_id)
cp "$work/good.cfg" "$work/startup.cfg"
destroy
deploy
wait_for 120 "the recorded refusal" refusal "$refused"
same_vm "after changing the config"
sudo containerlab destroy -t "$work/lab.clab.yml" --cleanup >/dev/null
mkdir -p "$work/clab-$LAB/og1/data" "$work/clab-$LAB/consoles"
deploy
wait_for "$LIMIT" "first-boot provisioning with the fixed startup config" provisioned "$refused"
logged "startup config applied (sha256 $sum)" || fail "provisioning did not report the fixed startup config applied"
[ "$(identity)" != "$id" ] || fail "expected a new VM"
wait_for 300 "SSH to net3 as root, with the startup config's password" guest true
wait_for 600 "LLDP on" lldp_on

log "PASS"
