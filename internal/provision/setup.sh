#!/bin/sh
# The Opengear invokes this script with tracing enabled.
set +xv
set -eu
# The usual umask, for the firmware's commands: on 25.11.9, the first ogcli
# creates the folder of access rights that every other user's login reads.
# The script's own files stay in its private work directory.
umask 022

# Rolling back a refused import stops the USB service and all its children.
# Run separately so we can still report the Opengear's reason. The second
# argument names the USB service, found from this process's cgroup. The
# rest of the first boot keeps the CPUs busy, so the script gets about ten
# times the default CPU weight.
if [ "${1-}" != apply ] && command -v systemd-run >/dev/null; then
	exec systemd-run --wait --quiet --collect -p CPUWeight=1000 --working-directory="$PWD" \
		/bin/sh ./setup.sh apply "$(sed -n 's|^0::.*/||p' /proc/self/cgroup)"
fi
service=${2-}

# ogconfig-srv.service does most of the work of ogcli, so it gets about ten
# times the default CPU weight until the result: in cgroup version 1's
# cpu.shares or version 2's cpu.weight, only where it has the default. An
# import can have systemd reload its units, which puts the default back
# early. report puts it back where begin raised it, if it is still raised.
shares=/sys/fs/cgroup/cpu/system.slice/ogconfig-srv.service/cpu.shares
weight=/sys/fs/cgroup/system.slice/ogconfig-srv.service/cpu.weight
raised_shares= raised_weight=
# swap writes $3 to the file $1 if it holds $2.
swap() {
	[ "$(cat "$1" 2>/dev/null)" = "$2" ] && echo "$3" >"$1"
}

begin() {
	marker=$1
	printf '\n%s started\n' "$marker" >/dev/console
	work=/tmp/$marker
	if ! mkdir -m 700 "$work"; then
		printf '\n%s failed creating a private directory for setup\n' "$marker" >/dev/console
		exit 1
	fi
	step='starting setup'
	result=
	trap 'report "$?"' 0
	exec >/dev/null 2>&1
	if swap "$shares" 1024 10001; then raised_shares=1; fi
	if swap "$weight" 100 1001; then raised_weight=1; fi
}

report() {
	set +e
	if [ -z "$result" ]; then
		# Keep the firmware's reason, not its spinner, progress or usage, and
		# of a Python traceback only the exception. The firmware also quotes
		# the config, which may be a password or a key. Leave that out, too,
		# and say where to look.
		reason=$(tr '\r' '\n' <"$work/output" | tr -cd '\11\12\40-\176' | awk '
			/^Traceback [(]most recent call last[)]:/ { trace=1; next }
			trace && (!length || /^[ \t]/) { next }
			{ gsub(/^[ \t]+|[ \t]+$/, "") }
			trace { trace=0; if (!/[{].error.: [{][}][}]$/) sub(/: .*["\047].*/, "") }
			# "12 | users[0].password=x", with "| ^^^" below the wrong line.
			/^[0-9]+ +[|]/ { line=$1; next }
			sub(/^[|] */, "") {
				if (/^\^/) $0="line " line
				else if (/^([^A-Z]|END$)/) next
				sub(/^Must be:$/, "The line must end with <<\047END\047")
			}
			# "near column 32: ^^^ssword=x^^^, Failed to parse key for value: x".
			# The text between the arrows can end with a line break.
			arrows { if (!sub(/^.*\^\^\^, /, "")) next; arrows=0 }
			!sub(/: \^\^\^.*\^\^\^, /, "; ") { arrows=sub(/: \^\^\^.*/, "") }
			{ sub(/ for value:.*/, " for value") }
			# "Error: "x" is not a valid SSH key", where x can have several
			# lines. Only show it if it is a word or number of about 20
			# characters at most, or something else of up to four.
			/^([*] |Error: |Type )/ {
				value=/Error: +["\047]/ && !(match($0, /Error: +.([A-Za-z]+|[0-9.\/]+|..?.?.?)["\047] /) && RLENGTH<32)
			}
			value {
				if (!/["\047] (is|are|has) /) next
				sub(/^.*["\047] /, "Error: a value ")
				value=0
			}
			{
				sub(/contents[.] .* is not a valid import command!/, "contents. Not a valid import command!")
				sub(/Disallowed variable .* declared/, "Disallowed variable declared")
			}
			# The line of a record counts from its command: name that.
			/import failed with/ { import=1 }
			sub(/^Type .ogcli help /, "see ogcli help ") {
				if (!import) next
				sub(/. for examples.*/, "")
			}
			!length || tolower($0) ~ /^(running (import|restore)|importing data|import failed with|rolling back config|rollback successful|(version|sku) check passed|see .?ogcli help (entities|operations)|usage: |[[]--|operation [.])/ { next }
			tolower($0) ~ /(pass?w|secret|communit|psk|token|key)[^ ]* *=|[$][0-9a-z]+[$]/ || seen[$0]++ { next }
			text && length(text)+length($0)>740 { more++; next }
			{ text=text sep $0; sep="; " }
			END { if (more) text=text "; and " more " more lines"; print substr(text, 1, 768) }')
		if [ -z "$reason" ] && [ "$1" != 0 ]; then reason="exit status $1"; fi
		result="failed $step: ${reason:-the setup script stopped early}"
	fi
	if [ -n "$raised_shares" ]; then swap "$shares" 10001 1024; fi
	if [ -n "$raised_weight" ]; then swap "$weight" 1001 100; fi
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

# The firmware also keeps the HTTPS certificate and its key in its
# configuration, and writes the files from there: after an upgrade, when it
# rolls back an import, and when some settings change. On a clone, those are
# the golden image's until this replaces them.
configure_https() {
	python3 -c '
import libogconfig
config = libogconfig.cfg_connect_secure("/tmp/ogcfgd.sock", "ogvm")
assert config is not None, "no connection to the configuration server"
https = config.get_by_path("services.https")
for name, file in ("certificate", "cert"), ("private_key", "key"):
    with open("/etc/config/cert/default." + file + ".pem", "rb") as f:
        https.set_blob(name, f.read())
config.commit()'
}

identity() {
	run 'removing the shared SSH keys' rm -f /etc/ssh/ssh_ca /etc/ssh/ssh_ca.pub /etc/ssh/ssh_host_*
	run 'making SSH keys' /etc/scripts/initialboot/initialboot-post-config-overlay.75.mk_ssh_files
	run 'checking SSH keys' /usr/libexec/openssh/sshd_check_keys
	run 'removing the shared HTTPS certificate' rm -f /etc/config/cert/default.*
	# The firmware's script leaves the key's mode to the umask. Only root
	# may read the key; anyone may read the certificate.
	umask 077
	run 'making an HTTPS certificate' /etc/scripts/initialboot/initialboot-post-config-overlay.71.mk_ssl_certs
	umask 022
	run 'sharing the HTTPS certificate' chmod 644 /etc/config/cert/default.cert.pem
	run 'saving the HTTPS certificate in the configuration' configure_https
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
