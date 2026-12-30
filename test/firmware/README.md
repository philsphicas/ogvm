# Disposable guests for CI

From the repository root on x86-64 Linux with local Docker, `sudo`, `unshare`,
`ip` (iproute2), `ping` (iputils), `/dev/net/tun` and `/dev/kvm`:

```sh
make image
IMAGE=ogvm:dev bash test/firmware/run.sh
```

Use the image built from the same checkout. `run.sh` reuses its build stage and
bind-mounts just `/usr/local/bin/ogvm` over the original. The `ogvm_testfw` build
accepts two extra RAUC compatible strings and trusts **only** the certificate
fingerprint set at link time. The normal build has neither the test pin nor a
setting to add it. Each run makes a new key in a disposable container, signs the
kernel, command line and plain RAUC bundles, and discards the key. Only verified
source archives and compiler objects are cached (`$XDG_CACHE_HOME/ogvm-testfw`,
by default `~/.cache/ogvm-testfw`). No guest, test binary or key is published.

* `ogvm-test-arm` has no executable ARM kernel. Each version carries a
  Linux release string and a `newc` initramfs in gzip. ogvm extracts them
  and boots the matching pinned kernel from the image on QEMU's emulated
  `virt` machine.
* `ogvm-test-x86` carries a small x86-64 Linux kernel with its initramfs,
  built for the image's Q35 VM under KVM. It uses the image's SeaBIOS.

Neither bundle has a working on-disk bootloader or a device-compatible
manifest. Before mounting the disk, `init` requires ogvm's virtual disk
property on ARM, or its QEMU firmware entry and VM serial number on x86.
ogvm selects the slot from the GRUB environment. The guest mounts that
slot's SquashFS, keeps settings on the boot partition, marks the slot good
and starts a login prompt on the system console. `ogcli` implements just the
commands and fields used by the setup script and tests. The serial cards echo
bytes back on the same port; there is no terminal server.

After showing its first login prompt, an unconfigured guest with a USB
controller watches for a stick with ext4 or FAT32 on the whole disk.
The console stays available while it waits. Of the
[USB provisioning options](https://resources.opengear.com/om/manuals/24.11.3/Content/Initial_Provisioning_via_USB_Key.htm)
it reads only `script=NAME` in `manifest.og`. The guest copies the files,
not the whole disk, to a read-only `tmpfs` and unmounts the stick so ogvm
can unplug it as soon as the script reports its result. It runs the script
with `sh` as root, in that copy of the stick's root directory, with output
on the console.

A finished script, an `ogcli` change or a root password change prevents
another run, even after a restart. The console still requires a password
change unless the script set root's password with `ogcli import` (`merge
users` with a SHA-512 crypt `hashed_password`). Root's last-change field
in `/etc/shadow` is zero until either method sets the password, then the
day of the change.

The test checks that the normal image refuses each bundle, then provisions
the VM with the test executable, checks the serial sockets, stops it and
checks that the normal image also refuses the saved VM without a bundle.
It restarts the container and logs in with the changed password to read the
hostname, slot, version, addresses and default route from the guest itself.

The [access checks](../e2e/access.sh) run on Docker's default bridge, without
`NET_ADMIN` or `/dev/net/tun`. Docker publishes 443 and 22 on free host
loopback ports. The tests watch for premature replies, listeners or `access`
in `status.json` during setup. A VM with no settings keeps the factory
login, whether `OGVM_ROOT_PASSWORD` is unset or empty. Only the factory
password is reported, never one set by the user or a startup config.
Making a golden image opens neither port.

On `net4` (CM) or `net3` (OM), BusyBox `udhcpc` gets a lease without a
gateway or DNS. On that address `tcpsvd` reports the DHCP options and
both socket addresses, then echoes bytes. The tests compare a 1 MiB
transfer on each port before and after a guest reboot and a container
restart. A second container on the bridge answers the first container,
but not its guest, even with a route through QEMU. Only these access
checks need the host loopback; the lab tests run in parallel in their own
network namespace. The echo service implements neither HTTPS nor SSH.

The [link checks](../e2e/network.sh) use the two first-boot VMs.
Each starts with peers on `net1` and `net3`. Only
`net3` must wait for carrier while provisioning replaces its factory
address. The test connects `net2` after boot, takes its peer down and up,
then removes and replaces `net3`. It compares `status.json` with the
guest driver's carrier and pings both ways before and after a guest reboot.
The veth peers share a private network namespace, so each ping is bound
to its interface to keep the default route from hiding a broken link.
After a container restart, neither 443 nor 22 may listen, with or without
a link added to the lab.
The [netwire tests](../../internal/netwire/netwire_test.go)
check that LLDP frames reach the TAP; SSH and LLDP neighbor discovery
still need the real firmware.

The [upgrade tests](../e2e/upgrade.sh) start a fresh VM per scenario: a
successful upgrade on both platforms, plus five interruptions on the
OM2248-10G. The peer on `net3` serves the second bundle for that platform
over HTTP. The peers run in a private network namespace with no external
links, with at most three tests at once. Only the first version includes
`stage-update`. It checks the exact bundle digest pinned at build time
before writing the inactive root, kernel, signatures and boot entry. ogvm
checks the signed kernel and command line as usual on every boot.

The tests compare the running slot, root filesystem version, `uname -r`
and command line with `status.json` and `ogvm show`. The x86 kernels have
different release suffixes. On the CM8148-10G the two carriers name
different pinned releases. The running kernel and the hash in `vm.json`
must match the right pin before the upgrade, on the new slot's first boot,
after a guest reboot and after a container restart. Each time, the guest
must randomize memory maps and place the stack above `0xb0000000`, beyond
the reach of a kernel with the old address space split. It must report
VFPv3 and NEON, but not VFPv4 or integer divide in ARM or Thumb mode.

The tests stop an active transfer after the guest has received a partial file,
interrupt a partial write, and stop the new slot at two separate checkpoints:
in the initramfs before mounting its root, and just before marking it good.
An incomplete install leaves the slot bad; an interrupted trial must fall back
to the old slot. Each interrupted VM then has to upgrade successfully. This
exercises ogvm's boot selection and recovery, not the vendor's installer.

The [golden image test](../e2e/golden.sh) powers off an OM2248-10G at its
first prompt, checks that it cannot run again and starts two clones from it
on one private bridge. They have different CPU counts, serial numbers, MACs,
machine IDs, SSH CAs, host keys and TLS certificates. The guest generates
real keys but runs no SSH or web server. The key check and reload that ogvm
requests load the public key and certificate into temporary files; the test
compares those with the files on disk. The clones must reach one another,
keep their identities across a restart and an upgrade of one clone, and
leave the golden image's disk, TPM state and metadata unchanged.

The [startup config test](../e2e/startup-config.sh) uses the repository's
[example](../../examples/containerlab/startup-config.cfg). On one OM2248-10G
it checks that a refused setting leaves the console available and that
restarting with a corrected file doesn't repeat setup. On a new VM it
interrupts the import after the address on `net1` answers a ping. The next
run gets a link on `net2` to let the import finish. It must start from a
fresh disk with the same identity: adding the address twice would fail.
The test checks both users on the console, the addresses, gateway, LLDP
setting and config digest. It checks both logins and the settings again
after a restart and after recreating the container with a changed file
that ogvm must ignore. The guest reads only the example's fields as data.
It does not execute the file or run an LLDP service.

With `# fixture: interrupt` in the startup config, the import pauses after
the first address unless a snapshot was restored. For a USB retry on a
fresh disk, plug in `net2` on the second attempt to release the pause
without changing the read-only stick.

The device test needs no bundle. For each OM2200 model, it starts the
image's QEMU paused, with everything a first boot has, including the
temporary network card, and quits it over QMP. QEMU ends at once if it
cannot place a device, and the test fails. If QEMU refuses the temporary
card, ogvm retries without it, which works but can take about twice as long.

This does not replace [pre-release testing with real firmware](../../README.md#development).

## Sources and licences

The scripts and configurations here are original to ogvm ([MIT](../../LICENSE)).
They use only the interfaces in this repository and public open-source software.
[build.sh](build.sh) pins and checks the upstream source downloads; the builder
uses the [Ubuntu 24.04 archive](https://packages.ubuntu.com/noble/) for its
toolchain. Its packages carry individual notices in `/usr/share/doc/*/copyright`.

| Component | Source and licence |
| --- | --- |
| x86 kernel and `gen_init_cpio` | [Linux 6.6.142](https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-6.6.142.tar.xz), GPL-2.0-only with Linux-syscall-note |
| ARM kernels, already in the normal image | [ogvm-kernels](https://github.com/philsphicas/ogvm-kernels), Linux under the same licence; the last two distinct `kernel` releases in [assets.txt](../../internal/assets/assets.txt) |
| Host network peers | [iproute2](https://www.kernel.org/pub/linux/utils/net/iproute2/), GPL-2.0-only; [iputils](https://github.com/iputils/iputils) `ping`, BSD-3-Clause |
| Static guest tools and shell | [BusyBox 1.37.0](https://busybox.net/downloads/busybox-1.37.0.tar.bz2), GPL-2.0-only |
| Guest C library, loader and compiler runtime | [glibc](https://sourceware.org/glibc/), LGPL-2.1-or-later; [libgcc](https://gcc.gnu.org/), GPL-3.0-or-later with GCC Runtime Library Exception |
| x86 `ssh-keygen` and its additional libraries (Ubuntu 24.04) | [OpenSSH portable](https://www.openssh.com/portable.html), BSD and other permissive licences; [libselinux](https://github.com/SELinuxProject/selinux/tree/main/libselinux), public domain; [PCRE2](https://github.com/PCRE2Project/pcre2), BSD-3-Clause with library exception |
| Signing and x86 guest certificates | [OpenSSL 3](https://openssl-library.org/) (`openssl`, `libcrypto`, `libssl` from Ubuntu 24.04), Apache-2.0 |
| Bundle creation | [RAUC](https://github.com/rauc/rauc), LGPL-2.1-or-later; [SquashFS tools](https://github.com/plougher/squashfs-tools), GPL-2.0-or-later |
| Build tools | [GCC](https://gcc.gnu.org/), [GNU Make](https://www.gnu.org/software/make/), [Bison](https://www.gnu.org/software/bison/), [ccache](https://ccache.dev/), GPL-3.0-or-later; [Flex](https://github.com/westes/flex), BSD-style |
| Build utilities | [curl](https://curl.se/), curl licence; [bzip2](https://sourceware.org/bzip2/), BSD-style; [XZ Utils](https://tukaani.org/xz/), public domain and GPL components; [gzip](https://www.gnu.org/software/gzip/), GPL-3.0-or-later; [elfutils](https://sourceware.org/elfutils/), GPL/LGPL |
| Unchanged [image](../../container/Dockerfile) | [ogvm-qemu](https://github.com/philsphicas/ogvm-qemu), GPL-2.0; [SeaBIOS VPD](https://github.com/philsphicas/seabios-vpd/blob/main/NOTICE), MIT, LGPL-3.0, GPL-3.0 and permissive components; [swtpm](https://github.com/stefanberger/swtpm), BSD-3-Clause; [Microsoft Go](https://github.com/microsoft/go), BSD-3-Clause with dependency licences in the image |
