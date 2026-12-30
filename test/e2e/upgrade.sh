#!/bin/sh
# End-to-end test of user-initiated firmware upgrades in containerlab, with
# real firmware: an OM2248-10G created from an older bundle is upgraded, with
# the firmware's own puginstall, to a newer one that a Linux node on net3
# serves over HTTP. Nothing reaches the internet.
#
#   OGVM_FIRMWARE=/path/to/older.raucb OGVM_UPGRADE=/path/to/newer.raucb \
#     test/e2e/upgrade.sh [SCENARIO...]
#
# Scenarios (default: all of them, each on a new VM):
#   upgrade        upgrade, reboot into the new slot, wait for the firmware
#                  to mark it booted, reboot again, and stop and start the
#                  container: it stays on the new slot
#   stop-download  stop the container while the bundle downloads
#   stop-install   stop the container while the bundle installs
#   stop-reboot    stop the container 5 s into the new slot's first boot
#   stop-booting   stop the container 25 s into the new slot's first boot,
#                  before the firmware marks it booted
#   kill-install   kill the container (docker kill) while the bundle installs
# After each stop, the same container is started again, with its VM: the
# VM must boot, on the slot the firmware chooses, with ogvm reporting it; the
# upgrade is then repeated to completion.
#
# Without both bundles it skips. It needs Docker, containerlab, sudo (for
# containerlab), jq, /dev/kvm and the image IMAGE (default ogvm:dev, from make
# image). The lab is LAB (default ogvm-e2e-up); it is destroyed at the end
# unless KEEP=1.
set -eu

if [ -z "${OGVM_FIRMWARE:-}" ] || [ -z "${OGVM_UPGRADE:-}" ]; then
	echo "SKIP: set OGVM_FIRMWARE (the older bundle) and OGVM_UPGRADE (the newer one)"
	exit 0
fi
IMAGE=${IMAGE:-ogvm:dev}
LAB=${LAB:-ogvm-e2e-up}
MEMORY=${OGVM_MEMORY:-4096}
here=$(cd "$(dirname "$0")" && pwd)
PEER_IMAGE=ogvm-e2e-peer:$(sha256sum <"$here/peer/Dockerfile" | cut -c1-12)
from=$(realpath "$OGVM_FIRMWARE")
to=$(realpath "$OGVM_UPGRADE")
og1=clab-$LAB-og1
url=http://10.0.1.1/upgrade.raucb

# Messages go to fd 3, the original stderr, even from a command whose
# output wait_for discards.
exec 3>&2
log() { printf '%s %s\n' "$(date +%T)" "$*" >&3; }
fail() {
	log "FAIL: $*"
	docker logs "$og1" 2>&1 | tail -20 >&3 || true
	exit 1
}
# destroy: destroy the lab, if deployed, and make sure its containers are gone.
destroy() {
	[ -f "$work/lab.clab.yml" ] || return 0
	sudo containerlab destroy -t "$work/lab.clab.yml" --cleanup >/dev/null 2>&1 || return 1
	! docker ps -aq --filter "label=containerlab=$LAB" | grep -q .
}
cleanup() {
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
# status_json: og1's status snapshot, also while its container is stopped.
# Only then is docker cp safe: ogvm replaces the file while it runs, and
# docker cp could copy only a part.
status_json() {
	json=$(node og1 ogvm show --json 2>/dev/null) || {
		[ "$(docker inspect -f '{{.State.Running}}' "$og1" 2>/dev/null)" = false ] || return 1
		json=$(docker cp "$og1:/data/status.json" - 2>/dev/null | tar -xOf - 2>/dev/null) || return 1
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
# boot_mark: og1's run and its boots so far, from one status snapshot of a
# running guest; anything else fails the test, with its diagnostics.
boot_mark() {
	snap=$(status_json) || fail "og1 has no status snapshot"
	printf '%s' "$snap" | jq -e '(.run_id // "") != "" and .state == "running"' >/dev/null ||
		fail "og1's guest is not running: $(printf '%s' "$snap" | jq -c '{state, error, provisioning}')"
	printf '%s' "$snap" | jq -c '{run_id, boots: (.boots // 0)}'
}
# rebooted_since MARK: MARK's run, og1's, has booted again since MARK.
rebooted_since() {
	snap=$(status_json) || return 1
	fatal "$snap"
	printf '%s' "$snap" | jq -e --argjson m "$1" '.state == "running" and .run_id == $m.run_id and (.boots // 0) > $m.boots' >/dev/null
}
# restarted_since MARK: a run of og1 after MARK's has booted.
restarted_since() {
	snap=$(status_json) || return 1
	fatal "$snap" "$(printf '%s' "$1" | jq -r .run_id)"
	printf '%s' "$snap" | jq -e --argjson m "$1" '.state == "running" and (.run_id // "") != "" and .run_id != $m.run_id' >/dev/null
}
logged() { docker logs "$og1" 2>&1 | grep -qF "$1"; }
# guest COMMAND: run COMMAND on the Opengear over SSH from web. It gives up
# after two minutes, so that a guest that stalls cannot hold up wait_for.
guest() {
	timeout 120 docker exec "clab-$LAB-web" sshpass -p TestUpgrade-2026 ssh -o StrictHostKeyChecking=no \
		-o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=5 \
		-o ServerAliveInterval=10 -o ServerAliveCountMax=3 root@10.0.1.2 "$@"
}
version_of() {
	docker run --rm --entrypoint unsquashfs -v "$1:/bundle.raucb:ro" "$IMAGE" -cat /bundle.raucb manifest.raucm |
		sed -n 's/^version=//p'
}

# check SLOT VERSION: the guest runs VERSION from SLOT, and ogvm says so.
check() {
	running=$(guest cat /etc/sw_version) || fail "no SSH to og1"
	[ "$running" = "$2" ] || fail "og1 runs firmware $running, not $2"
	guest rauc status | grep -q "^Booted from: .*($1)" || fail "og1 did not boot from $1"
	node og1 ogvm show >"$work/show"
	grep -q "^Boot  *$1, firmware $2 " "$work/show" || fail "ogvm show does not report $1, firmware $2"
	grep -E '^(Boot|Other slot) ' "$work/show" >&2
	log "og1 runs firmware $2 from $1"
}
# marked SLOT: the firmware has marked SLOT booted, which ends its trial;
# rauc then reports the slot's boot status as good.
marked() {
	rauc=$(guest rauc status --output-format=shell) || return 1
	n=$(printf '%s\n' "$rauc" | sed -n "s/^RAUC_SLOT_BOOTNAME_\([0-9]*\)='$1'\$/\1/p")
	[ -n "$n" ] && printf '%s\n' "$rauc" | grep -qx "RAUC_SLOT_BOOT_STATUS_$n='good'"
}
# up: wait for the guest to answer SSH on net3, after a boot.
up() { wait_for 600 "og1 to answer SSH" guest true; }
reboot_guest() {
	mark=$(boot_mark)
	guest 'reboot' >/dev/null 2>&1 || true
	wait_for 300 "og1 to boot again" rebooted_since "$mark"
	up
}
# restart stop|kill: stop (or kill) og1's container, start it again, with
# its VM, and link it to web again (its end of the link went with the
# container's network namespace).
restart() {
	mark=$(boot_mark)
	lines=$(docker logs "$og1" 2>&1 | wc -l)
	docker "$1" "$og1" >/dev/null
	docker wait "$og1" >/dev/null
	log "$1 og1: $(node_status)"
	if [ "$1" = stop ]; then
		# A clean stop: ogvm exits 0, without killing QEMU.
		[ "$(docker inspect -f '{{.State.ExitCode}}' "$og1")" = 0 ] || fail "og1 did not stop cleanly"
		if docker logs "$og1" 2>&1 | tail -n +"$((lines + 1))" | grep -q '^ogvm: killing '; then
			fail "ogvm killed QEMU"
		fi
	fi
	docker start "$og1" >/dev/null
	sudo containerlab tools veth create -a "$og1:net3" -b "clab-$LAB-web:eth1" >/dev/null ||
		fail "could not link og1 to web again"
	node web sh -c 'ip link set eth1 up && ip addr add 10.0.1.1/30 dev eth1'
	wait_for 300 "og1 to boot again" restarted_since "$mark"
	# What ogvm said about the boots since the stop.
	docker logs "$og1" 2>&1 | tail -n +"$((lines + 1))" | grep -E '^ogvm: (booting|undid|the guest rebooted|the previous run)' >&2 || true
	up
}
node_status() { docker inspect -f '{{.State.Status}}, exit code {{.State.ExitCode}}' "$og1"; }
# install: start puginstall in the guest, its output in /tmp/upgrade.log.
install() {
	guest "nohup puginstall $url >/tmp/upgrade.log 2>&1 </dev/null &"
}
installed() { upgrade_log_has 'Rauc bundle written'; }
# upgrade_log_has TEXT: puginstall's output has TEXT, which has no quotes.
upgrade_log_has() { guest "grep -q '$1' /tmp/upgrade.log"; }
# downloaded: the size of the bundle puginstall is downloading.
downloaded() { guest 'ls /tmp/bundle.* 2>/dev/null | head -1 | xargs -r stat -c %s'; }
downloading() { downloaded | grep -q '^[1-9]'; }

deploy() {
	destroy || fail "could not destroy the previous scenario's lab"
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
        - $from:/firmware.raucb:ro
      env:
        OGVM_MODEL: OM2248-10G
        OGVM_FIRMWARE: /firmware.raucb
        OGVM_MEMORY: "$MEMORY"
        OGVM_ROOT_PASSWORD: TestUpgrade-2026
        OGVM_NET3_ADDR: 10.0.1.2/30
        OGVM_NET3_GATEWAY: 10.0.1.1
    web:
      kind: linux
      image: $PEER_IMAGE
      binds:
        - $to:/srv/upgrade.raucb:ro
      exec:
        - ip addr add 10.0.1.1/30 dev eth1
        - busybox httpd -p 80 -h /srv
  links:
    - endpoints: ["og1:net3", "web:eth1"]
YAML
	log "deploying $LAB in $work"
	(cd "$work" && sudo containerlab deploy -t lab.clab.yml >/dev/null)
	wait_for 1200 "first-boot provisioning" provisioned
	up
	check platypus_0 "$v_from"
}

# upgrade: upgrade og1, and wait for the firmware to mark the new slot
# booted. Until then, a reboot ends the slot's trial and goes back to the old
# slot, as on a physical Opengear. After an upgrade from 25.11.9 to 26.11.1,
# the firmware marked it booted some 20 s after SSH answered.
upgrade() {
	install
	wait_for 600 "the install" installed
	reboot_guest
	check platypus_1 "$v_to"
	wait_for 600 "the firmware to mark platypus_1 booted" marked platypus_1
}
# finish: complete an upgrade after an interruption left og1 on the old slot.
finish() {
	log "upgrading again"
	upgrade
}

scenario_upgrade() {
	upgrade
	log "rebooting again"
	reboot_guest
	check platypus_1 "$v_to"
	log "stopping and starting the container"
	restart stop
	check platypus_1 "$v_to"
}

scenario_stop_download() {
	# Slow the download, so it can be caught.
	node web tc qdisc add dev eth1 root tbf rate 40mbit burst 64kb latency 400ms
	install
	wait_for 120 "the download to start" downloading
	sleep 5
	size=$(downloaded)
	full=$(node web stat -c %s /srv/upgrade.raucb)
	if [ "${size:-0}" -le 0 ] || [ "$size" -ge "$full" ]; then fail "the download is not under way ($size of $full bytes)"; fi
	restart stop
	check platypus_0 "$v_from"
	finish
}

# interrupt_install stop|kill
interrupt_install() {
	install
	wait_for 600 "the install to write the root file system" upgrade_log_has 'Copying image to rootfs'
	if upgrade_log_has 'Copying image to rootfs.* done'; then fail "the root file system was written before the $1"; fi
	restart "$1"
	# The firmware chooses: an incomplete install leaves the old slot, and
	# the slot it installed into marked bad.
	check platypus_0 "$v_from"
	grep -q "^Other slot  *platypus_1, firmware unknown; .* is marked bad" "$work/show" ||
		fail "ogvm show does not report platypus_1 marked bad"
	finish
}

# stop_in_first_boot SECONDS: stop og1 SECONDS into the new slot's first boot.
stop_in_first_boot() {
	install
	wait_for 600 "the install" installed
	mark=$(boot_mark)
	guest 'reboot' >/dev/null 2>&1 || true
	wait_for 300 "og1 to boot the new slot" rebooted_since "$mark"
	status '.slot == "platypus_1"' || fail "og1 did not boot the new slot"
	sleep "$1"
	restart stop
	# As after a power cut on hardware, the trial failed: the firmware falls
	# back to the old slot.
	logged "the previous run stopped during platypus_1's first boot" ||
		fail "ogvm did not report the failed trial (or there was none: the firmware may have marked platypus_1 booted before the stop)"
	check platypus_0 "$v_from"
	grep -q "^Boot .*falling back: platypus_1 (firmware $v_to), first in the boot order, did not finish its last boot" "$work/show" ||
		fail "ogvm show does not report the fall back"
	finish
}
scenario_stop_install() { interrupt_install stop; }
scenario_kill_install() { interrupt_install kill; }
scenario_stop_reboot() { stop_in_first_boot 5; }
# In testing, the firmware marked the new slot booted as early as 37 s
# into its first boot.
scenario_stop_booting() { stop_in_first_boot 25; }

docker build -q -t "$PEER_IMAGE" "$here/peer" >/dev/null
v_from=$(version_of "$from")
v_to=$(version_of "$to")
if [ -z "$v_from" ] || [ -z "$v_to" ]; then fail "cannot read the bundles' versions"; fi
[ "$v_from" != "$v_to" ] || fail "the bundles are both firmware $v_from"
log "upgrading from $v_from to $v_to"
[ $# -gt 0 ] || set -- upgrade stop-download stop-install stop-reboot stop-booting kill-install
for scenario; do
	case $scenario in
	upgrade | stop-download | stop-install | stop-reboot | stop-booting | kill-install) ;;
	*) fail "unknown scenario $scenario" ;;
	esac
done
for scenario; do
	log "scenario $scenario"
	deploy
	"scenario_$(echo "$scenario" | tr - _)"
	log "scenario $scenario: PASS"
done
log "PASS"
