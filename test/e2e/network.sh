#!/bin/sh
# End-to-end test of an Opengear's network ports in containerlab, with real
# firmware: an OM2248-10G (og1) with Linux peers on net1 and net3.
#
#   OGVM_FIRMWARE=/path/to/OM22xx-....raucb test/e2e/network.sh
#
# It checks static addressing (net1, and net3 with a gateway, replacing the
# factory 192.168.0.1, whose carrier waits for it), ping and LLDP both ways through the links, a link
# added after boot, a peer going down and up, and a link removed and added
# again. It waits on og1's status snapshot (status.json). It needs
# Docker, containerlab, sudo (for containerlab), jq, /dev/kvm and the image
# IMAGE (default ogvm:dev, from make image). The lab is LAB
# (default ogvm-e2e-net); it is destroyed at the end unless KEEP=1.
set -eu

: "${OGVM_FIRMWARE:?set OGVM_FIRMWARE to an OM22xx firmware bundle}"
IMAGE=${IMAGE:-ogvm:dev}
LAB=${LAB:-ogvm-e2e-net}
MEMORY=${OGVM_MEMORY:-4096}
PEER_IMAGE=ogvm-e2e-peer:latest
here=$(cd "$(dirname "$0")" && pwd)
firmware=$(realpath "$OGVM_FIRMWARE")

# Messages go to fd 3, the original stderr, even from a command whose
# output wait_for discards.
exec 3>&2
log() { printf '%s %s\n' "$(date +%T)" "$*" >&3; }
fail() {
	log "FAIL: $*"
	docker logs "clab-$LAB-og1" 2>&1 | tail -20 >&3 || true
	exit 1
}
cleanup() {
	if [ "${KEEP:-}" = 1 ]; then
		log "keeping the lab: sudo containerlab destroy -t $work/lab.clab.yml --cleanup"
		return
	fi
	sudo containerlab destroy -t "$work/lab.clab.yml" --cleanup >/dev/null 2>&1 || true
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
# guest VIA ADDRESS COMMAND: run COMMAND on the Opengear over SSH from VIA.
guest() {
	via=$1 address=$2
	shift 2
	node "$via" sshpass -p TestNetwork-2026 ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
		-o LogLevel=ERROR -o ConnectTimeout=5 "root@$address" "$@"
}
guest_has() { guest "$1" "$2" "$3" | grep -q -- "$4"; }
carrier() { [ "$(guest "$1" "$2" cat "/sys/class/net/$3/carrier" 2>/dev/null)" = "$4" ]; }
# status_json: og1's status snapshot, also while its container is stopped.
# Only then is docker cp safe: ogvm replaces the file while it runs, and
# docker cp could copy only a part.
status_json() {
	json=$(node og1 ogvm show --json 2>/dev/null) || {
		[ "$(docker inspect -f '{{.State.Running}}' "clab-$LAB-og1" 2>/dev/null)" = false ] || return 1
		json=$(docker cp "clab-$LAB-og1:/data/status.json" - 2>/dev/null | tar -xOf - 2>/dev/null) || return 1
	}
	[ -n "$json" ] && printf '%s\n' "$json"
}
# status JQ [RUN]: whether og1's status snapshot satisfies the jq predicate
# JQ; one that is fatal (of a run other than RUN) fails the test.
status() {
	snap=$(status_json) || return 1
	fatal "$snap" "${2:-}"
	printf '%s' "$snap" | jq -e "$1" >/dev/null
}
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
# port NAME: the jq filter for network port NAME in the snapshot.
port() { printf '(.ports[] | select(.name == "%s"))' "$1"; }
sees_og1() { node peer3 lldpcli show neighbors | grep -q 'SysName: *og1'; }
og1_sees_peers() { [ "$(guest peer3 10.0.1.2 lldpcli show neighbors | grep -c 'SysName: *peer[13]')" = 2 ]; }

docker build -q -t "$PEER_IMAGE" "$here/peer" >/dev/null
cat >"$work/lab.clab.yml" <<YAML
name: $LAB
topology:
  nodes:
    og1:
      kind: linux
      image: $IMAGE
      restart-policy: "no"
      devices: [/dev/kvm, /dev/net/tun]
      cap-add: [NET_ADMIN]
      binds:
        - $firmware:/firmware.raucb:ro
      env:
        OGVM_MODEL: OM2248-10G
        OGVM_FIRMWARE: /firmware.raucb
        OGVM_MEMORY: "$MEMORY"
        OGVM_ROOT_PASSWORD: TestNetwork-2026
        OGVM_HOSTNAME: og1
        OGVM_NET1_ADDR: 10.1.1.2/24
        OGVM_NET3_ADDR: 10.0.1.2/30
        OGVM_NET3_GATEWAY: 10.0.1.1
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
log "deploying $LAB in $work"
(cd "$work" && sudo containerlab deploy -t lab.clab.yml >/dev/null)

# Only net3's carrier waits for provisioning, which replaces its factory
# address; net1 has carrier as the guest starts. The first status snapshot
# with net1's carrier, and provisioning under way with the links followed
# and net3 wired, or done, settles it.
snapshot() {
	status_json >"$work/status" || return 1
	fatal "$(cat "$work/status")"
	jq -e "$(port net1).carrier and ((.provisioning_state == \"in_progress\" and .wiring == \"followed\" and ($(port net3) | .wired)) or .provisioning_state == \"complete\")" "$work/status" >/dev/null
}
wait_for 300 "net1's carrier" snapshot
jq -e '.provisioning_state == "in_progress"' "$work/status" >/dev/null || fail "net1 had no carrier before provisioning was done"
jq -e "$(port net3) | .wired and .held and (.carrier | not)" "$work/status" >/dev/null || fail "net3 was not wired, held, before provisioning was done"
jq -e "$(port net1) | .wired and .mtu == 9500 and (.held | not)" "$work/status" >/dev/null || fail "net1 was not wired, with MTU 9500"
jq -e '.wiring == "followed"' "$work/status" >/dev/null || fail "the links are not followed"
wait_for 1200 "first-boot provisioning" provisioned
logged "provisioning complete: root password set, net1 10.1.1.2/24, net3 10.0.1.2/30 via 10.0.1.1, hostname og1" ||
	fail "provisioning did not report the addresses"
wait_for 30 "net3's carrier" status "$(port net3) | .linked and .mtu == 9500 and (.held | not) and .carrier"

wait_for 120 "ping to net3's static address" node peer3 ping -c1 -W2 10.0.1.2
wait_for 60 "ping to net1's static address" node peer1 ping -c1 -W2 10.1.1.2
wait_for 60 "SSH to net3" guest peer3 10.0.1.2 true
# The firmware settles net3 for a minute or so after its carrier comes up:
# it installs the gateway's route, and SSH may briefly stop answering.
wait_for 120 "the default route via 10.0.1.1" guest_has peer3 10.0.1.2 "ip -4 route show default" "via 10.0.1.1 dev net3"
net3_addresses() { guest peer3 10.0.1.2 "ip -4 addr show dev net3" >"$work/net3"; }
wait_for 60 "net3's addresses" net3_addresses
grep -q "inet 10.0.1.2/30" "$work/net3" || fail "net3 lacks 10.0.1.2/30"
if grep -q "192.168.0.1" "$work/net3"; then fail "net3 still has 192.168.0.1"; fi

log "LLDP both ways"
node peer1 lldpd -I eth1,eth2
node peer3 lldpd -I eth1
guest peer3 10.0.1.2 'ogcli update services/lldp enabled=true' >/dev/null
wait_for 120 "peer3 to see og1 by LLDP" sees_og1
wait_for 120 "og1 to see peer1 and peer3 by LLDP" og1_sees_peers

log "a link added after boot"
sudo containerlab tools veth create -a "clab-$LAB-og1:net2" -b "clab-$LAB-peer1:eth2" >/dev/null 2>&1
node peer1 ip link set eth2 up
wait_for 30 "net2 to be linked" status "$(port net2) | .linked"
wait_for 30 "carrier on net2" carrier peer3 10.0.1.2 net2 1
wait_for 120 "og1 to see peer1 on net2 by LLDP" guest_has peer3 10.0.1.2 "lldpcli show neighbors ports net2" "SysName: *peer1"

log "the link's peer going down and up"
node peer1 ip link set eth2 down
wait_for 30 "net2's carrier to go" carrier peer3 10.0.1.2 net2 0
wait_for 30 "net2's peer going down to be reported" status "$(port net2) | .wired and (.linked | not) and (.carrier | not)"
node peer1 ip link set eth2 up
wait_for 30 "net2's carrier to return" carrier peer3 10.0.1.2 net2 1

log "a link removed and added again"
node peer3 ip link del eth1
wait_for 30 "net3 to be gone" status "$(port net3) | (.present | not) and (.carrier | not)"
wait_for 30 "net3's carrier to go" carrier peer1 10.1.1.2 net3 0
sudo containerlab tools veth create -a "clab-$LAB-og1:net3" -b "clab-$LAB-peer3:eth1" >/dev/null 2>&1
node peer3 sh -c 'ip link set eth1 up && ip addr add 10.0.1.1/30 dev eth1'
wait_for 60 "ping to net3 again" node peer3 ping -c1 -W2 10.0.1.2
node og1 ogvm show | grep -q "^net3 .*the container's net3, MTU 9500, carrier$" || fail "ogvm show does not report net3's link"
node og1 ogvm show | grep -q "net3 10.0.1.2/30 via 10.0.1.1" || fail "ogvm show does not report the addresses"

node og1 ogvm show --json | jq -e '.state == "running" and .wiring == "followed"' >/dev/null || fail "ogvm show --json does not print the status"

log "PASS"
