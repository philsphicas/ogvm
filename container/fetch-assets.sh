#!/bin/sh
# Installs the assets pinned in internal/assets/assets.txt into the asset
# store DEST, checking each download against its pinned SHA256:
#   DEST/qemu/BUILD/...        ogvm's QEMU build for each platform
#   DEST/bios/SHA256.bin       the OM2200 BIOS
#   DEST/kernels/SHA256.zImage the CM8100 ogvm kernels
# make assets runs it for ~/.cache/ogvm, the store a native ogvm uses by
# default (OGVM_ASSETS names another); a container image's store is
# /usr/share/ogvm.
set -eu
# The store is for every user: whatever the caller's umask, what is
# installed is readable by all.
umask 022

dest=${1:?usage: fetch-assets.sh DEST}
pins=$(dirname "$0")/../internal/assets/assets.txt
work=
# Whatever happens, remove the work directory and leave the store
# read-only. A signal exits through the same cleanup.
cleanup() {
	if [ -n "$work" ]; then
		chmod -R u+w "$work"
		rm -rf "$work"
	fi
	# Only the directories this script made writable: what is in them was
	# made read-only before it was published.
	chmod a+rx,a-w "$dest/qemu" "$dest/bios" "$dest/kernels" 2>/dev/null || true
}
for sub in qemu bios kernels; do
	if [ -L "$dest/$sub" ] || { [ -e "$dest/$sub" ] && [ ! -d "$dest/$sub" ]; }; then
		echo "$dest/$sub must be a directory (not a symlink); the store must hold its assets itself" >&2
		exit 1
	fi
done
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
mkdir -p "$dest/qemu" "$dest/bios" "$dest/kernels"
chmod u+w "$dest/qemu" "$dest/bios" "$dest/kernels"
# Work on the destination's file system, so that each final mv publishes a
# complete asset atomically.
work=$(mktemp -d "$dest/.fetch.XXXXXX")

# hash_is FILE SHA256 checks a file's SHA256, whatever its path contains.
hash_is() {
	[ "$(sha256sum <"$1" | cut -d' ' -f1)" = "$2" ] || { echo "$1 does not match its SHA256" >&2; return 1; }
}

fetch() { # URL SHA256 OUTPUT MAX_BYTES
	curl -q --fail --silent --show-error --location --retry 3 --proto '=https' --max-filesize "$4" -o "$3" "$1"
	hash_is "$3" "$2"
}

# published PATH checks that everything at or under PATH is read-only and
# readable by all, and directories and the programs in PATH/bin usable by all.
published() {
	[ -z "$(find "$1" -perm /222 -o -type f ! -perm -444 -o -type d ! -perm -555)" ] &&
		{ [ ! -d "$1/bin" ] || [ -z "$(find "$1/bin" -type f ! -perm -555)" ]; } ||
		{ echo "$1 must be read-only and usable by all" >&2; return 1; }
}

# small FILE KIB checks, without reading it, that a file is at most KIB KiB.
small() {
	[ -z "$(find "$1" -size +"$2"k)" ] || { echo "$1 is larger than $2 KiB" >&2; return 1; }
}

# check_qemu DIR MANIFEST_SHA256 checks a build as ogvm does: only regular
# files and directories (no symlinks or FIFOs), none larger than 256 MiB,
# the manifest (at most 1 MiB) against its pin, and every file against the
# manifest.
check_qemu() {
	[ -d "$1" ] && [ ! -L "$1" ] && [ -z "$(find "$1" ! -type f ! -type d)" ] &&
		[ -z "$(find "$1" -type f -size +262144k)" ] &&
		small "$1/share/doc/ogvm-qemu/build-manifest.txt" 1024 &&
		hash_is "$1/share/doc/ogvm-qemu/build-manifest.txt" "$2" &&
		(cd "$1" && sed -n '/^# Files (SHA256)$/,/^#/p' share/doc/ogvm-qemu/build-manifest.txt |
			grep -v '^#' | grep . | sha256sum -c --strict --quiet -) &&
		for program in "$1"/bin/*; do [ -x "$program" ] || return 1; done
}

# pinned KIND prints the pins' lines of KIND. As for ogvm, any white space
# separates their fields.
pinned() {
	grep "^[[:space:]]*$1[[:space:]]" "$pins"
}

pinned qemu >/dev/null && pinned bios >/dev/null && pinned kernel >/dev/null ||
	{ echo "$pins must pin a QEMU build, a BIOS and a kernel" >&2; exit 1; }
# Of the platforms that share a QEMU build, only one has its URL.
pinned qemu | while read -r _ _ build url _; do [ -z "$url" ] || echo "$build"; done >"$work/builds"
pinned qemu | while read -r _ _ build _; do
	grep -Fqx "$build" "$work/builds" ||
		{ echo "$pins names the QEMU build $build, but no line has its URL" >&2; exit 1; }
done
pinned qemu | while read -r _ _ build url sum manifest; do
	[ -n "$url" ] || continue
	if [ -e "$dest/qemu/$build" ] || [ -L "$dest/qemu/$build" ]; then
		check_qemu "$dest/qemu/$build" "$manifest" && published "$dest/qemu/$build" ||
			{ echo "$dest/qemu/$build does not match its pins; remove it and run this again" >&2; exit 1; }
		echo "QEMU build $build: already installed"
		continue
	fi
	echo "QEMU build $build: $url"
	fetch "$url" "$sum" "$work/qemu.tar.gz" 536870912
	tar -xzf "$work/qemu.tar.gz" -C "$work" --no-same-owner
	rm "$work/qemu.tar.gz"
	check_qemu "$work/ogvm-qemu-$build" "$manifest"
	# Everything but the top directory, which mv must update, is made
	# read-only before it is published, hidden entries included.
	find "$work/ogvm-qemu-$build" -mindepth 1 -exec chmod a+rX,a-w {} +
	chmod a+rx "$work/ogvm-qemu-$build"
	mv "$work/ogvm-qemu-$build" "$dest/qemu/$build"
	chmod a-w "$dest/qemu/$build"
done
pinned bios | while read -r _ name url sum; do
	target=$dest/bios/$sum.bin
	if [ -e "$target" ] || [ -L "$target" ]; then
		[ -f "$target" ] && [ ! -L "$target" ] && small "$target" 1024 && published "$target" && hash_is "$target" "$sum" ||
			{ echo "$target is not the pinned BIOS; remove it and run this again" >&2; exit 1; }
		continue
	fi
	echo "BIOS $name: $url"
	fetch "$url" "$sum" "$work/bios.bin" 1048576
	chmod a+r,a-w "$work/bios.bin"
	mv -T "$work/bios.bin" "$target"
done
pinned kernel | while read -r _ release url sum; do
	target=$dest/kernels/$sum.zImage
	if [ -e "$target" ] || [ -L "$target" ]; then
		[ -f "$target" ] && [ ! -L "$target" ] && small "$target" 65536 && published "$target" && hash_is "$target" "$sum" ||
			{ echo "$target is not the pinned kernel; remove it and run this again" >&2; exit 1; }
		continue
	fi
	echo "kernel $release: $url"
	fetch "$url" "$sum" "$work/kernel" 67108864
	chmod a+r,a-w "$work/kernel"
	mv -T "$work/kernel" "$target"
done
