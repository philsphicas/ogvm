#!/bin/bash
# Run in the disposable build container. Only compiler objects and
# hash-checked upstream sources go in /cache, never a key or a bundle.
set -euo pipefail
cd /tmp
export CCACHE_DIR=/cache/ccache
export PATH=/usr/lib/ccache:$PATH
jobs=$(nproc)

unpack() {
	local file=/cache/${1##*/}
	if [ ! -f "$file" ]; then
		curl -fsSL --retry 3 --remove-on-error --proto '=https' "$1" -o "$file"
	fi
	echo "$2  $file" | sha256sum -c
	tar xf "$file"
}

unpack https://busybox.net/downloads/busybox-1.37.0.tar.bz2 \
	3311dff32e746499f4df0d5df04d7eb396382d7e108bb9250e7b519b837043a4
for arch in x86 arm; do
	cross=
	if [ "$arch" = arm ]; then cross=arm-linux-gnueabihf-; fi
	mkdir "$arch"
	make -s -C busybox-1.37.0 O="/tmp/$arch" allnoconfig >/dev/null
	# BusyBox's allnoconfig resets even the symbols in KCONFIG_ALLCONFIG.
	sed 's/=y$//;s|.*|s/^# & is not set$/&=y/|' /src/busybox.config | sed -i -f - "$arch/.config"
	make -s -C "$arch" oldconfig </dev/null >/dev/null
	if grep -Fvx -f "$arch/.config" /src/busybox.config; then exit 1; fi
	make -s -C "$arch" -j"$jobs" CROSS_COMPILE="$cross" busybox >/dev/null
done

unpack https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-6.6.142.tar.xz \
	b2f6607a75cd27b2e368cf2d25e1637e1e0da9dfed4cda536658879eee6f2b70
ramfs() {
	cat <<EOF
dir /dev 0755 0 0
nod /dev/console 0600 0 0 c 5 1
dir /bin 0755 0 0
file /bin/busybox /tmp/$1/busybox 0755 0 0
file /init /src/init 0755 0 0
EOF
}
ramfs x86 >initramfs.list
make -s -C linux-6.6.142 KCONFIG_ALLCONFIG=/src/linux.config allnoconfig
if grep -v '^#' /src/linux.config | grep -Fvx -f linux-6.6.142/.config; then exit 1; fi
# Relink with a distinct uname -r for each slot, reusing the object tree.
for version in 1.0.0 2.0.0; do
	make -s -C linux-6.6.142 -j"$jobs" LOCALVERSION="-fixture-$version" bzImage
	cp linux-6.6.142/arch/x86/boot/bzImage "x86/kernel-$version.img"
done
ccache -s

# Use the last two distinct releases in the image's pins. Neither carrier
# is executable: ogvm supplies the ARM kernel on every boot.
mapfile -t releases < <(awk '$1 == "kernel" && !seen[$2]++ {print $2}' /assets.txt | tail -n 2)
if [ "${#releases[@]}" != 2 ]; then
	echo "the CM upgrade needs two different pinned kernel releases" >&2
	exit 1
fi
ramfs arm >initramfs.list
carrier() {
	{
		printf 'Linux version %s (fixture)\n' "$2"
		linux-6.6.142/usr/gen_init_cpio initramfs.list
	} | gzip -n >"arm/kernel-$1.img"
}
carrier 1.0.0 "${releases[0]}"
carrier 2.0.0 "${releases[1]}"

openssl genrsa -out key.pem 2048
openssl req -new -key key.pem -x509 -days 1 -subj /CN=fixture -out cert.pem
openssl x509 -in cert.pem -outform DER | sha256sum | cut -d' ' -f1 >/out/pin

# The clone test makes real keys and certificates, but runs no servers.
identity_tools() {
	local root=$1
	mkdir -p "$root/lib" "$root/libexec/openssh"
	cp /usr/bin/{ssh-keygen,openssl} "$root/bin"
	ldd /usr/bin/{ssh-keygen,openssl} | awk '$3 ~ /^\// {print $3} $1 ~ /^\/lib/ {print $1}' |
		sort -u | xargs cp -Lt "$root/lib"
	ln -s /usr/bin/identity "$root/libexec/openssh/sshd_check_keys"
	ln -s identity "$root/bin/python3"
	ln -s identity "$root/bin/systemctl"
	ln -s identity "$root/bin/systemd-machine-id-setup"
}

bundle() {
	local arch=$1 version=$2 dir=$1-$2 options="quiet panic=1 fixture.version=$2"
	mkdir "$dir"
	cp "$arch/kernel-$version.img" "$dir/kernel.img"
	cp -r /src/guest "$dir-root"
	chmod 755 "$dir-root"/bin/*
	echo "$version" >"$dir-root/version"
	if [ "$arch" = x86 ]; then
		identity_tools "$dir-root"
	else
		rm "$dir-root/bin/identity"
	fi
	if [ "$version" = 1.0.0 ]; then
		# Pin this run's update for this platform only.
		(cd /out && sha256sum "$arch-2.0.0.raucb") >"$dir-root/upgrade.sha256"
	else
		rm "$dir-root/bin/stage-update"
	fi
	mksquashfs "$dir-root" "$dir/rootfs.squashfs" -all-root -noappend -quiet -no-progress
	openssl dgst -sha256 -sign key.pem -out "$dir/kernel.sig.img" "$dir/kernel.img"
	printf %s "$options" | openssl dgst -sha256 -sign key.pem -out "$dir/cmdline.sig.img"
	printf 'version %s\nlinux BOOTNAME.bin\noptions %s\n' "$version" "$options" >"$dir/blsconf.img"
	# ogvm reads this file but implements slot selection itself.
	echo '# No bootloader on disk.' >"$dir/grub.cfg"
	cat >"$dir/manifest.raucm" <<EOF
[update]
compatible=ogvm-test-$arch
version=$version
[bundle]
format=plain
[image.rootfs]
filename=rootfs.squashfs
[image.kernel]
filename=kernel.img
[image.kernelsig]
filename=kernel.sig.img
[image.cmdlinesig]
filename=cmdline.sig.img
[image.blsconf]
filename=blsconf.img
EOF
	rauc bundle --cert cert.pem --key key.pem --signing-keyring cert.pem "$dir" "/out/$dir.raucb"
	du -h "/out/$dir.raucb"
}

for arch in arm x86; do
	bundle "$arch" 2.0.0
	bundle "$arch" 1.0.0
done
