#!/bin/sh
# The guest's commands are quoted so that its shell expands them.
# shellcheck disable=SC2016
#
# End-to-end test of a CM8148-10G in containerlab, with real firmware: og1
# with Linux peers on its switch ports net1 and net2 and on net3, and its
# serial port 1 cabled through a patch panel (console-xconnect) to a peer's
# console.
#
#   OGVM_FIRMWARE=/path/to/CM81xx-....raucb test/e2e/cm8100.sh
#
# It checks first-boot provisioning (static addresses on net1 and net3, with
# a gateway on net3), the switch ports with ogcli (net1 provisioned, net2
# created by hand; read back, traffic and a guest reboot), the serial port's
# carrier and data both ways, the console, a provisioning interrupted by a
# killed container, and a restarted and a recreated container keeping the
# VM's identity. (A restarted container loses its containerlab links, so
# the restart is checked on the console; containerlab deploy recreates a
# container with its links.) During and after a boot, it checks the CPU
# weight that ogvm gives background services for the start. It needs Docker,
# containerlab, sudo (for containerlab) and the image IMAGE (default
# ogvm:dev, from make image) and jq; no /dev/kvm. The lab is LAB (default
# ogvm-e2e-cm); it is destroyed at the end unless KEEP=1.
# CPUS (default 4) speeds up the emulated boots.
set -eu

: "${OGVM_FIRMWARE:?set OGVM_FIRMWARE to a CM81xx firmware bundle}"
IMAGE=${IMAGE:-ogvm:dev}
LAB=${LAB:-ogvm-e2e-cm}
CPUS=${CPUS:-4}
XC_IMAGE=${XC_IMAGE:-ghcr.io/philsphicas/console-xconnect:1.0.0}
here=$(cd "$(dirname "$0")" && pwd)
# Tagged by its Dockerfile, so runs of other versions never swap it.
PEER_IMAGE=ogvm-e2e-peer:$(sha256sum <"$here/peer/Dockerfile" | cut -c1-12)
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
# guest COMMAND: run COMMAND on the Opengear over SSH from peer3, to net3.
# It gives up after two minutes, so that a guest that stalls cannot hold
# up wait_for.
guest() {
	timeout 120 docker exec "clab-$LAB-peer3" sshpass -p Opengear1 ssh -o StrictHostKeyChecking=no \
		-o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=10 \
		-o ServerAliveInterval=10 -o ServerAliveCountMax=3 root@10.0.1.2 "$@"
}
guest_has() { guest "$1" | grep -q -- "$2"; }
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
# over: fatal for og1's status snapshot, if there is one yet.
over() {
	snap=$(status_json) || return 0
	fatal "$snap"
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

# carrier PORT: whether the guest sees carrier (DCD) on serial port PORT.
# serial_status PORT prints the guest's status line for serial port PORT;
# it fails if it cannot read it.
serial_status() {
	guest 'line=$(readlink -f /dev/serial/by-opengear-id/'"$1"'); grep "^${line#/dev/ttyS}:" /proc/tty/driver/serial'
}
carrier() { serial_status "$1" | grep -q '|CD'; }
no_carrier() { status=$(serial_status "$1") && ! printf '%s\n' "$status" | grep -q '|CD'; }
sent() { node peer1 grep -q "$1" /tmp/serial-in; }
# starting: fail the test if a background service has the default CPU weight
# although the guest is still starting.
starting() {
	weight=$(guest 'cat /sys/fs/cgroup/cpu/system.slice/ogtrapd-redis.service/cpu.shares; systemctl is-system-running' | tr '\n' ' ')
	case $weight in
	"51 "*) ;;
	"1024 running " | "1024 degraded ") log "the guest has started already: its CPU weights were not checked" ;;
	*) fail "a background service's CPU weight and the guest's state: ${weight:-none}" ;;
	esac
}
# started: whether the guest has started, and Docker the default CPU weight
# again.
started() {
	guest 'case $(systemctl is-system-running) in running | degraded) ;; *) exit 1 ;; esac
		systemctl show -p StartupCPUShares docker.service; cat /sys/fs/cgroup/cpu/system.slice/docker.service/cpu.shares' >"$work/weight" &&
		printf 'StartupCPUShares=51\n1024\n' | cmp -s - "$work/weight"
}
# console_shows TEXT: whether the console shows TEXT after a return, read
# with socat in the peer image. The input stays open meanwhile: the
# console takes a closed one as a client leaving.
console_shows() {
	(printf '\r' && sleep 5) | docker run --rm -i -v "$work/clab-$LAB/consoles/og1:/console" "$PEER_IMAGE" \
		socat -t 1 - UNIX-CONNECT:/console/console.sock | grep -q "$1"
}

docker build -q -t "$PEER_IMAGE" "$here/peer" >/dev/null
cat >"$work/lab.clab.yml" <<YAML
name: $LAB
topology:
  nodes:
    og1:
      kind: linux
      image: $IMAGE
      restart-policy: "no"
      devices: [/dev/net/tun]
      cap-add: [NET_ADMIN]
      binds:
        - $firmware:/firmware.raucb:ro
        - __clabNodeDir__/data:/data
        - __clabDir__/consoles:/consoles
      env:
        OGVM_MODEL: CM8148-10G
        OGVM_FIRMWARE: /firmware.raucb
        OGVM_CPUS: "$CPUS"
        OGVM_NET1_ADDR: 10.1.1.2/24
        OGVM_NET3_ADDR: 10.0.1.2/30
        OGVM_NET3_GATEWAY: 10.0.1.1
    # peer1 serves its console: a shell-less device that greets every
    # second and keeps what it receives.
    peer1:
      kind: linux
      image: $PEER_IMAGE
      binds:
        - __clabDir__/consoles/peer1:/var/console
      cmd: >-
        sh -c "rm -f /var/console/console.sock; exec socat UNIX-LISTEN:/var/console/console.sock,mode=666,fork
        SYSTEM:'(while sleep 1; do echo peer1-console; done) & cat >>/tmp/serial-in'"
      exec:
        - ip addr add 10.1.1.1/24 dev eth1
        - ip addr add 10.1.2.1/24 dev eth2
    peer3:
      kind: linux
      image: $PEER_IMAGE
      exec: ["ip addr add 10.0.1.1/30 dev eth1"]
    xc:
      kind: linux
      image: $XC_IMAGE
      network-mode: none
      restart-policy: "no"
      binds:
        - __clabDir__/consoles:/consoles
      env:
        XC_CABLES: |
          og1/port01 peer1/console
  links:
    - endpoints: ["og1:net1", "peer1:eth1"]
    - endpoints: ["og1:net2", "peer1:eth2"]
    - endpoints: ["og1:net3", "peer3:eth1"]
YAML
mkdir -p "$work/clab-$LAB/og1/data" "$work/clab-$LAB/consoles/peer1"
deploy() { (cd "$work" && sudo containerlab deploy -t lab.clab.yml >/dev/null); }
destroy() { (cd "$work" && sudo containerlab destroy -t lab.clab.yml >/dev/null); }
log "deploying $LAB in $work"
deploy

log "a provisioning interrupted by a killed container"
# The change starts as vm.json records the password being set.
vm_json_has() { sudo grep -q "$1" "$work/clab-$LAB/og1/data/vm.json" 2>/dev/null; }
log "waiting for the password change"
end=$(($(date +%s) + 2400))
until vm_json_has '"pending_root_password"'; do
	[ "$(date +%s)" -lt "$end" ] || fail "timed out waiting for the password change"
	# Done already: the password is recorded, or, once provisioning is
	# complete, cleared again.
	if vm_json_has '"root_password"' || status '.provisioning_state == "complete"'; then
		fail "the password change was done before it could be interrupted"
	fi
	sleep 0.2
done
docker kill "clab-$LAB-og1" >/dev/null
vm_json_has '"pending_root_password"' || fail "the password change was done before the kill: the interruption was missed"
# SIGKILL leaves the run's last snapshot.
killed=$(field .run_id)
recorded=$(sudo grep -o '"[a-z_]*password[a-z_]*"' "$work/clab-$LAB/og1/data/vm.json" | tr '\n' ' ')
log "killed during provisioning; vm.json had recorded: ${recorded:-no password yet}"
destroy
deploy
wait_for 2400 "first-boot provisioning" provisioned "$killed"
logged "provisioning complete: root password set, net1 10.1.1.2/24, net3 10.0.1.2/30 via 10.0.1.1, hostname og1" ||
	fail "provisioning did not report the addresses"
id=$(identity)
log "og1 is instance $id"

wait_for 300 "SSH to net3" guest true
# Disabling module loading alone still lets the kernel spend minutes
# running modprobe during first-boot configuration.
guest '[ "$(cat /proc/sys/kernel/modules_disabled)" = 1 ] &&
	helper=$(cat /proc/sys/kernel/modprobe) && [ ! -x "$helper" ]' ||
	fail "the guest kernel can still load modules or run its module helper"
guest 'systemctl is-active --quiet tpm2-abrmd.service' ||
	fail "the TPM broker did not start"
guest_has "ip -4 addr show dev net3" "inet 10.0.1.2/30" || fail "net3 lacks 10.0.1.2/30"
if guest_has "ip -4 addr show dev net3" "192.168.0.1"; then fail "net3 still has 192.168.0.1"; fi
wait_for 120 "the default route via 10.0.1.1" guest_has "ip -4 route show default" "via 10.0.1.1 dev net3"

log "the switch ports with ogcli"
guest "ogcli create conn mode=\\\"static\\\" physif=\\\"net2\\\" ipv4_static_settings.address=\\\"10.1.2.2\\\" ipv4_static_settings.netmask=\\\"255.255.255.0\\\"" >/dev/null
switch_ports() {
	guest 'ogcli get conns' | grep -q 'address="10.1.1.2"' &&
		guest 'ogcli get conns' | grep -q 'address="10.1.2.2"' &&
		node peer1 ping -c1 -W2 10.1.1.2 && node peer1 ping -c1 -W2 10.1.2.2 &&
		guest 'ping -c1 -W2 10.1.1.1 && ping -c1 -W2 10.1.2.1'
}
wait_for 300 "net1 and net2 to be read back and to pass traffic" switch_ports

log "the serial port, cabled to peer1's console"
wait_for 120 "carrier on port01" carrier port01
guest 'p=/dev/serial/by-opengear-id/port01; stty -F $p 9600 raw -echo; timeout 5 cat $p' | grep -q peer1-console ||
	fail "port01 does not receive from peer1's console"
guest 'printf "from-og1-port01\n" >/dev/serial/by-opengear-id/port01'
wait_for 30 "peer1's console to receive from port01" sent from-og1-port01
docker stop "clab-$LAB-xc" >/dev/null
wait_for 60 "port01's carrier to go" no_carrier port01
docker start "clab-$LAB-xc" >/dev/null
wait_for 60 "port01's carrier to return" carrier port01

log "the console"
console_shows 'og1 login:' || fail "the console does not show og1's login prompt"
node og1 ogvm show | grep -q '^Serial ports .*; connected: port01$' || fail "ogvm show does not report port01's cable"

log "a guest reboot"
run=$(field .run_id) boots=$(field .boots)
guest 'nohup sh -c "sleep 2; reboot" >/dev/null 2>&1 &'
wait_for 120 "the reboot" status ".run_id == \"$run\" and .boots > $boots and .state == \"running\""
wait_for 1200 "SSH after the reboot" guest true
starting
# Emulated, the firmware may still be reapplying its connections minutes
# after it answers SSH.
wait_for 900 "the switch ports after the reboot" switch_ports
wait_for 120 "carrier on port01 after the reboot" carrier port01
wait_for 900 "the end of the start and of its CPU weights" started

log "a restarted container"
docker stop "clab-$LAB-og1" >/dev/null
since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
docker start "clab-$LAB-og1" >/dev/null
wait_for 120 "the restarted run" status "(.run_id // \"\") != \"\" and .run_id != \"$run\" and .state == \"running\" and .provisioning_state == \"complete\"" "$run"
wait_for 1200 "the login prompt after the restart" console_shows 'og1 login:'
[ "$(identity)" = "$id" ] || fail "the restarted container has another identity"
if docker logs --since "$since" "clab-$LAB-og1" 2>&1 | grep -q "first boot:"; then fail "the restarted container provisioned again"; fi

log "a recreated container"
destroy
deploy
wait_for 1200 "SSH after recreating the container" guest true
[ "$(identity)" = "$id" ] || fail "the recreated container has another identity"
if logged "first boot:"; then fail "the recreated container provisioned again"; fi
wait_for 900 "the switch ports after recreating the container" switch_ports
wait_for 120 "carrier on port01 after recreating the container" carrier port01
wait_for 900 "the end of the start and of its CPU weights" started

log "PASS"
