#!/bin/sh
# End-to-end test of golden images, with real firmware: it makes a golden
# image with OGVM_GOLDEN_MAKE=1, then runs two clones of it, mounted
# read-only, in containerlab, on one Ethernet segment (a bridge in a Linux
# node, web, cabled to each clone's net3).
#
#   OGVM_FIRMWARE=/path/to/bundle.raucb [OGVM_MODEL=OM2248-10G] \
#     [OGVM_UPGRADE=/path/to/newer.raucb] test/e2e/golden.sh
#
# It checks that:
# - making the golden image exits 0, and the golden image never runs;
# - each clone is provisioned, with its own SSH keys, HTTPS certificate and
#   machine ID, which sshd and the web server use, and its own MAC
#   addresses and serial number; and c2 runs with other CPUs than the
#   golden image's (on OM2200, the normalized BIOS does not measure them);
# - the clones reach each other on the segment;
# - a clone keeps its identity when its container is stopped and started, and
#   when its firmware rolls back an import;
# - with OGVM_UPGRADE, a newer bundle that web serves, a clone upgrades
#   with puginstall and keeps its identity, and the other clone is
#   unaffected;
# - the golden image is unchanged.
#
# OGVM_MODEL is OM2248-10G (the default) or CM8148-10G. Without
# OGVM_FIRMWARE it skips. It needs Docker, containerlab, sudo (for
# containerlab), /dev/kvm and the image IMAGE (default ogvm:dev, from make
# image). The lab is LAB (default ogvm-e2e-golden); it is destroyed at the
# end unless KEEP=1. Each VM has OGVM_MEMORY MiB (default 2048): the two
# clones run at once.
set -eu

if [ -z "${OGVM_FIRMWARE:-}" ]; then
	echo "SKIP: set OGVM_FIRMWARE to a firmware bundle"
	exit 0
fi
IMAGE=${IMAGE:-ogvm:dev}
LAB=${LAB:-ogvm-e2e-golden}
MODEL=${OGVM_MODEL:-OM2248-10G}
MEMORY=${OGVM_MEMORY:-2048}
here=$(cd "$(dirname "$0")" && pwd)
PEER_IMAGE=ogvm-e2e-peer:$(sha256sum <"$here/peer/Dockerfile" | cut -c1-12)
firmware=$(realpath "$OGVM_FIRMWARE")
upgrade=
[ -z "${OGVM_UPGRADE:-}" ] || upgrade=$(realpath "$OGVM_UPGRADE")
case $MODEL in
OM2248-10G) platform=om2200 ;;
CM8148-10G) platform=cm8100 ;;
*)
	echo "OGVM_MODEL=$MODEL: use OM2248-10G or CM8148-10G" >&2
	exit 1
	;;
esac

log() { printf '%s %s\n' "$(date +%T)" "$*" >&2; }
fail() {
	log "FAIL: $*"
	for c in c1 c2; do
		docker logs "clab-$LAB-$c" 2>&1 | tail -10 >&2 || true
	done
	exit 1
}
destroy() {
	[ -f "$work/lab.clab.yml" ] || return 0
	sudo containerlab destroy -t "$work/lab.clab.yml" --cleanup >/dev/null 2>&1 || return 1
	! docker ps -aq --filter "label=containerlab=$LAB" | grep -q .
}
cleanup() {
	docker rm -f "$maker" >/dev/null 2>&1 || true
	if [ "${KEEP:-}" = 1 ]; then
		log "keeping the lab: sudo containerlab destroy -t $work/lab.clab.yml --cleanup"
		return
	fi
	if ! destroy; then
		log "FAIL: could not destroy the lab: sudo containerlab destroy -t $work/lab.clab.yml --cleanup"
		exit 1
	fi
	sudo rm -rf "$work"
}
if docker ps -aq --filter "label=containerlab=$LAB" | grep -q .; then
	log "a lab named $LAB exists already: destroy it, or set LAB to another name"
	exit 1
fi
work=$(mktemp -d)
golden=$work/golden
# The container that makes the golden image: this run's alone.
maker=$LAB-make-$(basename "$work")
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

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
logged() { docker logs "clab-$LAB-$1" 2>&1 | grep -qF "$2"; }
boots() { docker logs "clab-$LAB-$1" 2>&1 | grep -c '^ogvm: booting ' || true; }
booted_more() { [ "$(boots "$1")" -gt "$2" ]; }
# address CLONE: the clone's address on the segment.
address() { case $1 in c1) echo 10.0.1.2 ;; c2) echo 10.0.1.3 ;; esac }
# guest CLONE COMMAND: run COMMAND on CLONE over SSH from web.
guest() {
	to=$1
	shift
	timeout 120 docker exec "clab-$LAB-web" sshpass -p TestGolden-2026 ssh -o StrictHostKeyChecking=no \
		-o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=5 \
		-o ServerAliveInterval=10 -o ServerAliveCountMax=3 "root@$(address "$to")" "$@"
}
up() { wait_for 900 "$1 to answer SSH" guest "$1" true; }
# recorded FIELD: the SHA256 the golden image recorded as FIELD (disk_sha256
# or tpm_sha256); sum FILE: the SHA256 of its FILE.
recorded() { sudo sed -n "s/.*\"$1\": \"\([0-9a-f]*\)\".*/\1/p" "$golden/vm.json" | head -1; }
sum() { sudo sha256sum "$golden/$1" | cut -d' ' -f1; }
unchanged() {
	[ "$(sum disk.qcow2)" = "$disk_sum" ] || fail "the golden image's disk changed"
	[ "$(sum tpm/tpm2-00.permall)" = "$tpm_sum" ] || fail "the golden image's TPM state changed"
	sudo cmp -s "$golden/vm.json" "$work/golden.json" || fail "the golden image's vm.json changed"
}
# identity CLONE: the clone's machine ID, SSH host key, the host key sshd
# serves, its HTTPS certificate and the one the web server serves, in
# $work/CLONE.identity; it fails unless it has all five.
identity() {
	guest "$1" 'cat /etc/machine-id;
		ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub | cut -d" " -f2;
		openssl x509 -noout -fingerprint -sha256 -in /etc/config/cert/default.cert.pem;
		echo | timeout 20 openssl s_client -connect 127.0.0.1:443 2>/dev/null | openssl x509 -noout -fingerprint -sha256' >"$work/$1.identity" || return 1
	node web sh -c "ssh-keyscan -t ed25519 $(address "$1") 2>/dev/null | ssh-keygen -lf - | cut -d' ' -f2" >>"$work/$1.identity"
	[ "$(grep -c . "$work/$1.identity")" -eq 5 ]
}
# check_identity CLONE: CLONE has its own identity, which its services use.
# Just after a boot, an emulated guest may take a while to serve it all.
check_identity() {
	wait_for 600 "$1's identity" identity "$1"
	[ "$(line "$1" 2)" = "$(line "$1" 5)" ] || fail "$1's sshd serves another host key than its own"
	[ "$(line "$1" 3)" = "$(line "$1" 4)" ] || fail "$1's web server serves another certificate than its own"
}
line() { sed -n "${2}p" "$work/$1.identity"; }
# kept_identity WHEN: c1 still has the identity in $work/c1.before.
kept_identity() {
	check_identity c1
	cmp -s "$work/c1.before" "$work/c1.identity" || fail "c1's identity changed $1"
}
show() { node "$1" ogvm show >"$work/$1.show" && cat "$work/$1.show"; }
field() { sed -n "s/^$2  *//p" "$work/$1.show"; }

docker build -q -t "$PEER_IMAGE" "$here/peer" >/dev/null

log "making a golden $MODEL from $(basename "$firmware")"
mkdir -p "$golden"
start=$(date +%s)
docker run --name "$maker" --device /dev/kvm -v "$golden:/data" -v "$firmware:/firmware.raucb:ro" \
	-e OGVM_GOLDEN_MAKE=1 -e OGVM_MODEL="$MODEL" -e OGVM_FIRMWARE=/firmware.raucb -e OGVM_MEMORY="$MEMORY" \
	"$IMAGE" >"$work/make.log" 2>&1 || {
	tail -20 "$work/make.log" >&2
	fail "making the golden image failed"
}
docker rm "$maker" >/dev/null
log "made the golden image in $(($(date +%s) - start)) s"
grep -q '^ogvm: made the golden image' "$work/make.log" || fail "ogvm did not report the golden image made"
disk_sum=$(recorded disk_sha256)
tpm_sum=$(recorded tpm_sha256)
if [ -z "$disk_sum" ] || [ -z "$tpm_sum" ]; then fail "the golden image recorded no SHA256s"; fi
sudo cp "$golden/vm.json" "$work/golden.json"
docker run --rm --entrypoint ogvm -v "$golden:/data:ro" "$IMAGE" show /data >"$work/golden.show" 2>&1 || true
grep -q '^Golden image  *made ' "$work/golden.show" || fail "ogvm show does not report the golden image: $(cat "$work/golden.show")"
# It must be refused at once; if it ran, the cleanup removes it.
if timeout 120 docker run --rm --name "$maker" --device /dev/kvm -v "$golden:/data:ro" "$IMAGE" >"$work/run.log" 2>&1; then
	fail "the golden image ran"
fi
grep -q 'is a golden image, which never runs' "$work/run.log" || fail "running the golden image: $(cat "$work/run.log")"
unchanged

web_binds=
[ -z "$upgrade" ] || web_binds="binds: [\"$upgrade:/srv/upgrade.raucb:ro\"]"
clone() {
	cat <<YAML
    $1:
      kind: linux
      image: $IMAGE
      restart-policy: "no"
      devices: [/dev/kvm, /dev/net/tun]
      cap-add: [NET_ADMIN]
      binds:
        - $golden:/golden:ro
      env:
        OGVM_GOLDEN: /golden
        OGVM_ROOT_PASSWORD: TestGolden-2026
        OGVM_NET3_ADDR: $(address "$1")/24
$([ "$1" != c2 ] || echo "        OGVM_CPUS: \"$c2_cpus\"")
YAML
}
# The golden image has the model's CPUs; c2 runs with fewer.
case $platform in
om2200) c2_cpus=2 ;;
cm8100) c2_cpus=1 ;;
esac
cat >"$work/lab.clab.yml" <<YAML
name: $LAB
topology:
  nodes:
$(clone c1)
$(clone c2)
    web:
      kind: linux
      image: $PEER_IMAGE
      $web_binds
      exec:
        - ip link add br0 type bridge
        - ip link set eth1 master br0
        - ip link set eth2 master br0
        - ip link set br0 up
        - ip addr add 10.0.1.1/24 dev br0
        - mkdir -p /srv
        - busybox httpd -p 80 -h /srv
  links:
    - endpoints: ["c1:net3", "web:eth1"]
    - endpoints: ["c2:net3", "web:eth2"]
YAML
log "deploying $LAB in $work"
start=$(date +%s)
(cd "$work" && sudo containerlab deploy -t lab.clab.yml >/dev/null)
for c in c1 c2; do
	wait_for 1800 "$c's first-boot provisioning" logged "$c" "provisioning complete"
	logged "$c" "SSH keys, HTTPS certificate and machine ID made anew" || fail "$c did not make its own identity"
done
log "both clones provisioned in $(($(date +%s) - start)) s"
for c in c1 c2; do
	up "$c"
	show "$c" | grep -E '^(Instance|Clone|net3|Provisioning) ' >&2
	grep -q '^Clone  *of the golden image /golden ' "$work/$c.show" || fail "ogvm show does not report $c a clone"
	check_identity "$c"
done
[ "$(field c1 net3)" != "$(field c2 net3)" ] || fail "the clones have the same net3 MAC address"
serial() { field "$1" Instance | sed -n 's/.*serial number \([^ ,)]*\).*/\1/p'; }
s0=$(serial golden) s1=$(serial c1) s2=$(serial c2)
if [ -z "$s0" ] || [ -z "$s1" ] || [ -z "$s2" ]; then fail "ogvm show reports no serial numbers: '$s0' '$s1' '$s2'"; fi
if [ "$s1" = "$s2" ] || [ "$s1" = "$s0" ] || [ "$s2" = "$s0" ]; then fail "the clones share a serial number: $s0, $s1, $s2"; fi
log "serial numbers: golden image $s0, clones $s1, $s2"
field c2 Resources | grep -q "this run has $c2_cpus CPUs" || fail "c2 does not run with $c2_cpus CPUs: $(field c2 Resources)"
for i in 1 2 3; do
	[ "$(line c1 "$i")" != "$(line c2 "$i")" ] || fail "the clones share $(line c1 "$i")"
done
log "the clones have their own machine IDs, SSH host keys and HTTPS certificates"
guest c1 ping -c 3 -W 2 10.0.1.3 >/dev/null || fail "c1 cannot reach c2"
unchanged

log "stopping and starting c1's container"
n=$(boots c1)
docker stop "clab-$LAB-c1" >/dev/null
docker start "clab-$LAB-c1" >/dev/null
sudo containerlab tools veth create -a "clab-$LAB-c1:net3" -b "clab-$LAB-web:eth1" >/dev/null 2>&1
node web ip link set eth1 master br0
node web ip link set eth1 up
wait_for 600 "c1 to boot again" booted_more c1 "$n"
up c1
cp "$work/c1.identity" "$work/c1.before"
kept_identity "across a restart"
unchanged

# The firmware rolls back an import if one of its commands fails, but not
# the first. It then writes its files from its configuration again.
log "importing a config that c1's firmware refuses"
guest c1 'printf "ogcli replace system/%s <<\047END\047\n%s=\"%s\"\nEND\n" hostname hostname refused timezone timezone Nowhere >/tmp/refused.cfg
	nohup ogcli import /tmp/refused.cfg >/tmp/refused.log 2>&1 </dev/null &'
wait_for 600 "the rollback" guest c1 "grep -q 'rollback successful' /tmp/refused.log"
kept_identity "when its firmware rolled back an import"

if [ -n "$upgrade" ]; then
	other=$(guest c2 cat /etc/sw_version) || fail "no SSH to c2"
	log "upgrading c1 from web"
	guest c1 "nohup puginstall http://10.0.1.1/upgrade.raucb >/tmp/upgrade.log 2>&1 </dev/null &"
	wait_for 900 "the install" guest c1 "grep -q 'Rauc bundle written' /tmp/upgrade.log"
	n=$(boots c1)
	guest c1 reboot >/dev/null 2>&1 || true
	wait_for 600 "c1 to boot the new slot" booted_more c1 "$n"
	up c1
	running=$(guest c1 cat /etc/sw_version)
	show c1 >/dev/null
	grep -E '^(Boot|Other slot) ' "$work/c1.show" >&2
	grep -q "^Boot  *platypus_1, firmware $running " "$work/c1.show" || fail "c1 did not upgrade into platypus_1"
	[ "$running" != "$other" ] || fail "c1 still runs firmware $other"
	# The new firmware writes its files from its configuration, too. Its
	# service for that also reports success if it couldn't, so wait for a
	# certificate that is newer than the boot.
	wait_for 600 "c1's firmware to write the certificate" guest c1 \
		'test "$(stat -c %Y /etc/config/cert/default.cert.pem)" -gt "$(($(date +%s) - $(cut -d. -f1 /proc/uptime)))"'
	kept_identity "with the upgrade"
	still=$(guest c2 cat /etc/sw_version) || fail "no SSH to c2 after c1's upgrade"
	[ "$still" = "$other" ] || fail "c2 runs firmware $still, not $other"
	log "c1 runs firmware $running; c2 still runs $other"
	unchanged
fi
log "the golden image is unchanged"
log "PASS"
