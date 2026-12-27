#!/bin/sh
# The Opengear invokes this script with tracing enabled.
set +xv
set -eu
umask 077

# Rolling back a refused import stops the USB service and all its children.
# Run separately so we can still report the Opengear's reason. The second
# argument names the USB service, found from this process's cgroup.
if [ "${1-}" != apply ] && command -v systemd-run >/dev/null; then
	exec systemd-run --wait --quiet --collect --working-directory="$PWD" \
		/bin/sh ./setup.sh apply "$(sed -n 's|^0::.*/||p' /proc/self/cgroup)"
fi
service=${2-}

begin() {
	marker=$1
	printf '\n%s started\n' "$marker" >/dev/console
	work=/tmp/$marker
	if ! mkdir "$work"; then
		printf '\n%s failed creating a private directory for setup\n' "$marker" >/dev/console
		exit 1
	fi
	step='starting setup'
	result=
	trap 'report "$?"' 0
	exec >/dev/null 2>&1
}

report() {
	set +e
	if [ -z "$result" ]; then
		# Keep the firmware's reason, not its spinner, progress or credentials.
		reason=$(tr '\r' '\n' <"$work/output" | tr -cd '\11\12\40-\176' | awk '
			{ sub(/^[ \t]+/, ""); line=tolower($0) }
			!length || line ~ /^(running (import|restore)|importing data|import failed with the following error|rolling back config|rollback successful|(version|sku) check passed)/ { next }
			line ~ /password|secret|[$]6[$]|private key/ { next }
			{ text=text sep $0; sep="; "; if (length(text) >= 768) exit }
			END { print substr(text, 1, 768) }')
		if [ -z "$reason" ] && [ "$1" != 0 ]; then reason="exit status $1"; fi
		result="failed $step: ${reason:-the setup script stopped early}"
	fi
	rm -f "$work/output" "$work/conns"
	# ogvm unplugs the stick when it sees the result, and systemd then kills
	# the USB service if it is still running. So report once it has ended.
	if [ -n "$service" ] && printf '\n%s %s\n' "$marker" "$result" >"$work/result" &&
		systemd-run --no-block --quiet --collect -p After="$service" \
			/bin/sh -c 'cat "$0/result" >/dev/console; rm -r "$0"' "$work"; then
		return
	fi
	printf '\n%s %s\n' "$marker" "$result" >/dev/console
	rm -r "$work"
}

run() {
	step=$1
	shift
	"$@" >"$work/output" 2>&1
}

identity() {
	run 'removing the shared SSH keys' rm -f /etc/ssh/ssh_ca /etc/ssh/ssh_ca.pub /etc/ssh/ssh_host_*
	run 'making SSH keys' /etc/scripts/initialboot/initialboot-post-config-overlay.75.mk_ssh_files
	run 'checking SSH keys' /usr/libexec/openssh/sshd_check_keys
	run 'removing the shared HTTPS certificate' rm -f /etc/config/cert/default.*
	run 'making an HTTPS certificate' /etc/scripts/initialboot/initialboot-post-config-overlay.71.mk_ssl_certs
	run 'loading the HTTPS certificate' systemctl reload-or-restart nginx
	run 'removing the shared machine ID' rm -f /etc/machine-id
	run 'making a machine ID' systemd-machine-id-setup
}

address() {
	port=$1 gateway=$4 factory=$5
	set -- "ipv4_static_settings.address=\"$2\"" "ipv4_static_settings.netmask=\"$3\""
	if [ -n "$gateway" ]; then set -- "$@" "ipv4_static_settings.gateway=\"$gateway\""; fi
	if [ "$factory" = true ]; then
		# Replace the factory address, leaving DHCP and IPv6 alone.
		step="finding the factory connection on $port"
		ogcli get conns >"$work/conns" 2>"$work/output"
		id=$(awk -F'"' -v port="$port" '
			/^ogcli get conn / { id=mode=nic=addr="" }
			/^  id=/ { id=$2 }
			/^  mode=/ { mode=$2 }
			/^  physif=/ { nic=$2 }
			/^  ipv4_static_settings.address=/ { addr=$2 }
			id && mode=="static" && nic==port && addr=="192.168.0.1" { print id; exit }' "$work/conns")
		if [ -z "$id" ]; then
			echo "no factory connection on $port" >"$work/output"
			exit 1
		fi
		run "setting $port" ogcli update conn "$id" "$@"
	else
		run "setting $port" ogcli create conn 'mode="static"' "physif=\"$port\"" "$@"
	fi
}

finish() {
	run 'saving the configuration' sync
	# An import may have replaced root's password or left the factory
	# password expired. Report just the need for a change, not the hash.
	step="checking whether root must change the password"
	changed=$(awk -F: '$1=="root" { print $3; found=1 } END { exit !found }' /etc/shadow 2>"$work/output")
	if [ "$changed" = 0 ]; then
		result=factory
	else
		result=complete
	fi
}
