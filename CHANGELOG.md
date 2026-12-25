# Changelog

What changes with each version of ogvm, for those who run it. The notes of a release start with its section here.

<!-- Keep each paragraph and list item on one line: release notes show line breaks as they are. No comments below this one: a release stops at them. -->

## 0.3.2

**Several CM8100 VMs that share too few CPUs, or one VM on a single CPU, restart much faster and run commands much faster.** Too few means that the host has fewer CPUs for them than they have virtual CPUs together; by default, each VM has two. The virtual CPUs of a VM often wait for each other. Until now, a waiting one kept a host CPU busy, even if the other one needed it to go on. Now, after a very short time, it sleeps for a moment and lets the other one run. With 0.3.1, it took especially long until such a VM could be reached over SSH from another network, because the firmware's connection manager kept exceeding its own time limits. These are the times of CM8148-10G VMs with firmware 26.11.1 and 2 vCPUs each, with both versions on the same host:

| | 0.3.1 | 0.3.2 |
|---|---:|---:|
| A restart of four VMs at the same moment on four CPUs, until the login prompt | 152 s | 90 s |
| The same restart, until a login over SSH works from the same network | 138 s | 68 s |
| Eight test commands in the shell of each VM (starting programs, a Python loop, three `ogcli` queries), while all four run them | 7.3 s | 4.6 s |
| A restart of one VM on a single CPU, until a login over SSH works from the same network | 163 s | 60 s |
| The eight test commands in that VM | 12.9 s | 4.6 s |

The times of the four VMs are averages of eight starts with each version, and those of the single VM are averages of two. The 12.9 seconds come from only one of the two starts with 0.3.1: in the other one, the VM was still busy starting after 20 minutes, and the commands took between 40 and 121 seconds.

**With enough CPUs, a CM8100 VM is a little faster too,** above all when it starts programs. These are the times of one CM8148-10G:

| | 0.3.1 | 0.3.2 |
|---|---:|---:|
| A restart, until the login prompt | 50.7 s | 48.5 s |
| The eight test commands | 4.15 s | 3.83 s |
| Of these, `ogcli get ports` alone | 1.89 s | 1.75 s |

Each value is the average of two VMs. The times of 0.3.1 were measured again for this comparison, so they differ slightly from those in the notes of 0.3.1.

The first setup of a new VM got about 5% faster: with six VMs being set up at the same time, it took 3 minutes 17 seconds instead of 3 minutes 27 (averages of 12 VMs with each version).

All of this comes from a new QEMU and new kernels. Existing CM8100 VMs get them at their next start. Nothing changes for OM2200 VMs.

### Fixed

- If one virtual CPU of a CM8100 VM changed program code while another one was running it, the other one could go on with the old code. A program that writes code in one thread and runs it in another could run into this. It has only been seen in tests made to provoke it. They no longer show it, although it is still possible in very rare cases ([ogvm-qemu#19](https://github.com/philsphicas/ogvm-qemu/pull/19)).

### Before you upgrade

- **Existing VMs** and clones start with the new image as they are, and existing golden images can still be cloned.
- **Going back to 0.3.1** needs no preparation: the 0.3.1 image also starts VMs that have run with 0.3.2.
- **If you use an asset store of your own,** for example because you run ogvm natively, without its container image, update it too: CM8100 VMs need the new QEMU build and kernels. In this version's source, `make assets` updates the per-user store, by default `~/.cache/ogvm`, and `sh container/fetch-assets.sh DIR` any other.
- **Coming from a version before 0.3.0,** please also read "Before you upgrade" in the [notes of 0.3.0](https://github.com/philsphicas/ogvm/releases/tag/v0.3.0), above all if you may want to go back.

## 0.3.1

**CM8100 VMs are faster than with 0.3.0.** These are the times of a CM8148-10G with firmware 26.11.1 and the default 2 vCPUs, with both versions on the same host:

| | 0.3.0 | 0.3.1 |
|---|---:|---:|
| A new VM, until its first setup is complete | 2 min 52 s | 2 min 39 s |
| A restart, until the login prompt | 60 s | 51 s |
| Eight test commands in its shell (starting programs, a Python loop, three `ogcli` queries), together | 5.0 s | 4.1 s |
| Of these, `ogcli get ports` alone | 2.2 s | 1.8 s |

Each value is the average of two VMs. The times of 0.3.0 were measured again for this comparison, so they differ slightly from those in the notes of 0.3.0.

The difference comes from a faster QEMU. Existing CM8100 VMs get it at their next start.

**New OM2200 VMs with firmware 26.11.1 are ready in about half the time.** In a test on a busy host, the first setup of an OM2248-10G took 4 minutes instead of almost 9. After it, such a VM keeps one more network interface, `eth0`, which leads nowhere, until it is restarted or reboots ([#85](https://github.com/philsphicas/ogvm/pull/85)).

### Before you upgrade

- **Existing VMs** and clones start with the new image as they are, and existing golden images can still be cloned.
- **Going back to 0.3.0** needs no preparation: the 0.3.0 image also starts VMs that have run with 0.3.1.
- **If you run ogvm natively,** without its container image, update its asset store too, because CM8100 VMs need the new QEMU build. In this version's source, `make assets` updates the per-user store, by default `~/.cache/ogvm`, and `sh container/fetch-assets.sh DIR` any other.
- **Coming from a version before 0.3.0,** please also read "Before you upgrade" in the [notes of 0.3.0](https://github.com/philsphicas/ogvm/releases/tag/v0.3.0), above all if you may want to go back.

## 0.3.0

**CM8100 VMs are much faster.** These are the times of a CM8148-10G with firmware 26.11.1 and the default 2 vCPUs, with both versions on the same host:

| | 0.2.0 | 0.3.0 |
|---|---:|---:|
| A new VM, until its first setup is complete | 9 to 10 minutes | a little over 3 minutes |
| A restart, until the login prompt | 3 minutes | 1 minute |
| Eight test commands in its shell (starting programs, a Python loop, three `ogcli` queries), together | 20 seconds | 5 seconds |
| Of these, `ogcli get ports` alone | 10 seconds | 2.4 seconds |

This comes from a faster QEMU, new kernels and a shorter first setup. Existing CM8100 VMs get the new QEMU and kernels at their next start. OM2200 VMs, which run under KVM, were fast already; they gain a few seconds, mostly in their first setup.

### Fixed

- A CM8100 VM with firmware 25.11.9 or 26.08.2 could freeze: its console stopped, and it no longer answered on the network until it was restarted ([ogvm-kernels#6](https://github.com/philsphicas/ogvm-kernels/pull/6)).
- A CM8100 VM with any firmware could also crash, with `Insufficient stack space to handle exception!` on its console ([ogvm-kernels#3](https://github.com/philsphicas/ogvm-kernels/pull/3), [ogvm-kernels#7](https://github.com/philsphicas/ogvm-kernels/pull/7)).
- In a CM8100 VM with two or more vCPUs, a program could read outdated data and possibly overwrite memory that no longer belonged to it. A program made to provoke this fault did read outdated data in a small test VM. On a CM8148, it has not been seen ([ogvm-kernels#6](https://github.com/philsphicas/ogvm-kernels/pull/6)).
- Making a golden image of an OM2248-10G failed with firmware 26.11.1 ([#78](https://github.com/philsphicas/ogvm/pull/78)).
- If the first setup of a VM whose hostname ends in "login" was interrupted, it could leave a root shell open on the console when it resumed, for whoever attached to the console next. With a hostname that ends in "password", the resumed setup failed ([#73](https://github.com/philsphicas/ogvm/pull/73)).
- If a new VM restarts during its first boot and a slow or busy host is the likely reason, ogvm now says so, and what helps ([#74](https://github.com/philsphicas/ogvm/pull/74)).

### Before you upgrade

- **Existing VMs** and clones start with the new image as they are, and existing golden images can still be cloned.
- **Going back to 0.2.0:** once a CM8100 VM has started with 0.3.0, the 0.2.0 image can no longer start it. If you may want to go back, stop the VM and copy its whole directory before its first start with 0.3.0.
- **Stopping a CM8100 VM:** for the firmware, `docker stop` is like a power cut. File data that it hasn't written to its disk by then is lost, and that can now be more than before: with the default 2 GiB of memory, about 315 MiB of such data can pile up before Linux slows programs down, instead of about 125. To keep the data, shut the VM down from the inside, for example with `poweroff` in its shell.
- **Large programs:** a single program in a CM8100 VM now has 1,776 MiB of address space instead of 3,056. In tests with firmware 26.08.2 and 26.11.1, the firmware's own programs stayed far below that. It can matter for large programs that you have added, for example in containers.
- **Your own device rules or scripts:** in CM8100 VMs, the virtual terminals `/dev/tty0` to `/dev/tty63` no longer exist, and at boot, udev rules no longer get events for drivers, buses and most built-in kernel modules. Events for devices still come, and the serial console is unchanged.
- **Waiting for the first setup:** `ogvm show --json` now reports `provisioning_state` as `complete` as soon as the setup is done. The console only takes your input once the login prompt is back, usually a few seconds later.
