# Changelog

What changes with each version of ogvm, for those who run it. The notes of a release start with its section here.

<!-- Keep each paragraph and list item on one line: release notes show line breaks as they are. No comments below this one: a release stops at them. -->

## 0.6.1

### Fixed

- Clones of a golden image keep their own HTTPS certificate and key. Until now, a clone's web server went back to the golden image's after a firmware upgrade, after an import or startup config that the firmware rolled back, and after changes of some settings. That key is the same for all clones of an image. A new clone now also saves its own certificate and key in the firmware's configuration, from which the firmware writes the files. Existing clones stay as they are: make them again, or install a certificate of their own on them.

## 0.6.0

**OM2200 VMs with firmware 25.11.9 or 26.08.2 are much faster on hosts with AMD CPUs.** There, this firmware used a slow clock, which held up everything the Opengear did. It now uses the CPU's time stamp counter (TSC). If your host doesn't allow that, ogvm says so in its log, see [The OM2200's clock](https://github.com/philsphicas/ogvm/blob/v0.6.0/README.md#the-om2200s-clock).

**VMs are faster on hosts that have huge pages turned off.** Some container images turn them off for the whole host when they start. Some time after a VM has started, ogvm's QEMU now gets huge pages all the same, if the host has Linux 6.1 or later and doesn't merge equal memory pages (KSM). That takes 2 to 4% more memory. To prevent it, start the container with `-e QEMU_HUGE_PAGES=host`. VMs still start fastest if the host has huge pages turned on, see [CPUs and memory](https://github.com/philsphicas/ogvm/blob/v0.6.0/README.md#cpus-and-memory).

| On a host with huge pages turned off | 0.5.0 | 0.6.0 |
|---|---:|---:|
| OM2248-10G, firmware 25.11.9: new VM, until its setup is complete | 1,660 s | 630 s |
| OM2248-10G, firmware 25.11.9: restart, until SSH answers | 153 s | 77 s |
| OM2248-10G, firmware 26.11.1: new VM, until its setup is complete | 445 s | 264 s |
| OM2248-10G, firmware 26.11.1: restart, until the login prompt | 72 s | 68 s |
| OM2248-10G, firmware 26.11.1: eight shell commands together | 10.0 s | 5.0 s |
| CM8148-10G, firmware 26.11.1: new VM, until its setup is complete | 242 s | 231 s |
| CM8148-10G, firmware 26.11.1: restart, until the login prompt | 56 s | 52 s |
| CM8148-10G, firmware 26.11.1: eight shell commands together | 4.8 s | 4.1 s |

We ran the two versions side by side, on a host with an AMD EPYC 7763 and WSL 2. The times are averages of two or three pairs of VMs; those for firmware 25.11.9 come from one pair. For the restarts with firmware 26.11.1 and for new CM8148-10G VMs, they are too close together to be sure of a difference. With huge pages turned on, VMs with firmware 26.11.1 gain little.

**OM2200 VMs no longer get stuck while booting on a busy host,** for example when many containers start at once. With older versions of ogvm, that could happen with any firmware: the console stayed empty, or the boot stopped until the load was gone, and sometimes for good.

**After a full host disk has paused an OM2200, its clock now lags by the length of the pause,** like a CM8100's, until NTP corrects it or the container is restarted. With 0.5.0 and firmware 26.11.1, the whole pause passed at once when the Opengear went on. This needs Linux 5.16 or later on the host.

**New OM2200 VMs with firmware 26.08.2 are ready sooner.** While this firmware sets up its ports, it looks thousands of times for a network interface, `eth0`, that the VM lacks. On a slow host, that could take so long that the firmware restarted and began again. Such a VM now has a temporary `eth0` during its first boot, as VMs with firmware 26.11.1 already did.

### Fixed

- On a slow or busy host, upgrading an OM2200 to firmware 26.11.1 could fail: the new firmware ran out of time at its first start and restarted, and the Opengear went back to the old one. For that start, the VM now has the temporary `eth0`, too, so that it takes much less time.
- The log of an OM2200's Opengear no longer fills up with a login that can't start. The hardware has a second port for a local console, over USB, and the Opengear runs a login on it. The VM lacked that port, so the login failed and started again and again, up to 4 times a second with firmware 25.11.9. Now the VM has the port, with nothing plugged in.

### Before you upgrade

**To continue a VM with 0.6.0, create a new container with the same mounts and the same settings.** If nothing is mounted at the VM's directory (`/data`, unless you set `OGVM_DIR`), as in the quick start, the VM is inside its container and is deleted with it, also when `docker compose up -d` replaces the container. [Copy it out](https://github.com/philsphicas/ogvm/blob/v0.6.0/README.md#keeping-a-vm) first.

Existing VMs and clones get all this, with a new QEMU, at their next start. No firmware upgrade is needed. In our tests, OM2200 VMs unlocked their disks as before, also after going back to 0.5.0.

## 0.5.0

**In our CM8100 tests, x86-64 programs started much faster in the Opengear's Docker containers.** Longer computations can gain much less: compressing 256 MiB took only about 3% less time. Restarting the VM and running the Opengear's own commands took about as long as before.

| CM8148-10G, firmware 26.11.1 | 0.4.0 | 0.5.0 |
|---|---:|---:|
| `docker version` in an x86-64 container | 21.8 s | 6.7 s |
| Two SSH connections in a row to an x86-64 OpenSSH server in a container | 45.8 s | 19.1 s |
| `gzip -1` in an x86-64 container (256 MiB of zeros, all in memory) | 15.5 s | 15.1 s |
| First start of a new VM, from container start to the login prompt | 195.8 s | 201.6 s |
| A restart, from container start to the login prompt | 56.3 s | 57.2 s |
| Eight shell commands together (starting programs, a Python loop, three `ogcli` queries) | 5.06 s | 5.02 s |

We ran the two versions side by side, each VM with 2 vCPUs and 2 GiB of memory, swapping their sets of four host CPUs between runs. First starts varied much more than the 6 seconds between the averages: in eight runs with empty VM directories, they took 158 to 280 seconds with 0.4.0 and 167 to 307 seconds with 0.5.0.

The other rows give the average of two runs each. We timed each restart once. For each x86-64 test we took the median of three tries per run, and for the eight commands the median of four rounds.

**A program in a CM8100 VM again has 3,056 MiB of address space,** as on a physical CM8148, instead of the 1,776 MiB it had in 0.4.0. The VM also randomizes memory addresses as the hardware does. Its CPU is still a Cortex-A15, but like the CM8148's Cortex-A9 it no longer offers integer divide or VFPv4.

**New CM8100 VMs get the disk of a physical CM8148:** 29.18 GiB instead of 8, with the same partitions as on the hardware. `/mnt/nvram`, where the Opengear keeps its logs and its Docker containers and images, now has 25 GiB instead of about 3.9, so what fits on a CM8148 fits in the VM too. The same goes for new golden images and their clones. See [CM8100](https://github.com/philsphicas/ogvm/blob/v0.5.0/README.md#cm8100).

In two more pairs of first starts where only the disk layout changed, the login prompt came about 4 seconds later on average with the larger disk. That difference was well within the variation from one first start to the next. On the host, a new CM8100 VM's disk took 1.8 to 1.9 GiB after its first setup, 540 to 590 MiB more than before, and it grows from there as the Opengear writes to it. A new golden image's disk took 160 to 360 MiB more, and a clone's 190 to 280 MiB more.

**If the host's disk fills up, the Opengear now pauses, and ogvm lets it go on once 1 GiB is free there again.** ogvm says so in its log, and `ogvm show` says since when the Opengear has been paused (in its JSON, the field `paused`). Once there is space again, the Opengear goes on within about a minute and finishes what it was writing to its disk, but a CM8100's clock lags by the length of the pause afterwards, and an OM2200's may, until NTP corrects it or the container is restarted. With 0.4.0, a full disk ended a CM8100 VM's container, and an OM2200 VM froze without a word from ogvm until you restarted its container. While the disk is full, `status.json` can't be updated, so `ogvm show` in the container now also reads a copy that the runner keeps in memory; see [Waiting for a VM](https://github.com/philsphicas/ogvm/blob/v0.5.0/README.md#waiting-for-a-vm).

**OM2200 VMs now run on the same QEMU as CM8100 VMs, 10.0.16 instead of 9.2.4.** Once a full host disk has space again, the new QEMU first finishes the writes that were held up, and only then lets the Opengear go on. With 9.2.4, the Opengear could give up on those writes if the pause had lasted more than about 30 seconds. In our tests with firmware 25.11.9 and 26.11.1, the file that the Opengear was writing was intact after a pause of more than two and a half minutes, and also after a restart. We found no clear slowdown: in four pairs of new OM2248-10G VMs with firmware 25.11.9, one with 0.4.0 and one with 0.5.0 side by side, their first starts, restarts, shutdowns, disk, SSH, serial ports, CPU use and memory differed by no more than the usual variation between runs, or were a little better. The image holds only one QEMU now, so it is about 216 MB smaller and about 24 MB less to download. Existing OM2200 VMs and clones get the new QEMU at their next start. In our tests, their TPM measurements stayed the same, so the Opengear unlocked its disk as before.

### Also new

- `ogvm show` gives the size of the VM's disk.
- If a VM restarted by itself early in a boot, while only its kernel was running and nothing had been written to its disk yet, its next start could bring up the second, unused system with factory settings. After first-boot setup succeeds, ogvm now stays with the system you set up and stops with an error that names the likely causes. On a VM without setup, this protection starts at the first login prompt. If the error keeps coming back, for example under a container restart policy, check the VM's settings and TPM state, restore a backup or create a new VM. After a restart later in the boot, the second system can still come up, and [firmware upgrades](https://github.com/philsphicas/ogvm/blob/v0.5.0/README.md#firmware-upgrades) still fall back as before.
- If the Opengear does fall back to a slot that hasn't booted since it was installed, `ogvm show` warns, even on later starts, that the original settings and root password may not apply.

### Fixed

- On a new VM with firmware 25.11.9, only root could sign in over SSH or on the console after ogvm's setup, until the Opengear restarted. Other users got `Permission denied` after their password. The web GUI and firmware 26.11.1 weren't affected.
- With firmware 25.11.9, the Opengear can now use the USB stick with your files from `/usb`. With 0.4.0 it didn't mount the stick, because the stick's file system had a feature that this firmware doesn't know. Firmware 26.08.2 and 26.11.1 weren't affected. If firmware 25.11.9 doesn't run the script on your stick, you can run it by hand, see [Your own USB stick](https://github.com/philsphicas/ogvm/blob/v0.5.0/README.md#your-own-usb-stick).
- All users can now read a new clone's SSH public keys and HTTPS certificate, for example to show a key's fingerprint. With 0.4.0, only root could. Existing clones stay as they are.
- With firmware 25.11.9, the Opengear can miss the USB stick with ogvm's setup while it is busy with its first boot. That happened to nearly every clone of an OM2200 golden image, and on a busy host it could happen to a new VM, too. After 10 minutes, ogvm reported that the setup had failed, and the VM ran on without your settings; a clone also kept the golden image's SSH keys, HTTPS certificate and machine ID. ogvm still waits at most 10 minutes for the setup to start, but now plugs the stick in again every 2 minutes until then. If you have a clone whose setup failed like this, delete it and create it again.
- If the firmware refuses a startup config, ogvm no longer copies passwords or keys from it into its log, `status.json` and `ogvm show`. The firmware's errors can quote them, for example a password without quotes, or a private SSH key pasted instead of the public one. ogvm now leaves out what may be one, and says where to look in the config. If you have shared the log of such a failed setup, change the password or key. If the setup of a VM failed like this with an older version, the VM still shows the old error, so delete it and create it again. Errors that only mention the word password are no longer left out, and if there are too many errors, ogvm says how many lines are missing.
- On a very slow host, ogvm gave up if QEMU took more than 10 seconds for its first answer, and the container ended. It now waits up to a minute.
- On a slow disk, the status of a running Opengear now stays much more up to date. ogvm waited until the disk had stored each new `status.json`, so scripts that check `updated` could take the Opengear for dead. After a crash of the host, `status.json` can now be out of date or, rarely, empty until the next `ogvm run`.

### Before you upgrade

**To continue a VM with 0.5.0, create a new container with the same mounts and the same settings.** If nothing is mounted at the VM's directory (`/data`, unless you set `OGVM_DIR`), as in the quick start, the VM is inside its container and is deleted with it, also when `docker compose up -d` replaces the container. [Copy it out](https://github.com/philsphicas/ogvm/blob/v0.5.0/README.md#keeping-a-vm) first.

**Existing CM8100 VMs and clones get the new QEMU, CPU features and kernels at their next start.** No firmware upgrade is needed. If an ARM program you installed yourself uses `SDIV`, `UDIV` or VFPv4 instructions, it will stop with `Illegal instruction`. Use a build for the CM8148's Cortex-A9 instead.

If you use your own asset store (`OGVM_ASSETS`), update it with `sh container/fetch-assets.sh DIR` from the 0.5.0 source or unset `OGVM_ASSETS` to use the image's store.

**Existing VMs, golden images and clones keep their disk** and work with 0.5.0 as they are: ogvm never resizes a disk, and a clone always has its golden image's size. For the larger disk, create a new VM; it can take over the old one's configuration from `ogcli export` as its [startup config](https://github.com/philsphicas/ogvm/blob/v0.5.0/README.md#startup-config).

**A CM8100 VM with a 29.18 GiB disk can't go back to 0.4.0 or older.** 0.5.0 creates every new CM8100 VM and golden image with that disk, and a clone always has its golden image's. The older versions refuse such a VM, with an error such as `ogvm: /data/disk.qcow2 is not the VM's 8 GiB qcow2 disk`, and 0.5.0 can still use it afterwards. All other VMs can go back to 0.4.0, even after they have run with 0.5.0. `ogvm show` tells which disk a VM has.

**Back up OM2200 VMs before their first start with 0.5.0:** stop the VM and [copy its whole directory](https://github.com/philsphicas/ogvm/blob/v0.5.0/README.md#the-vm-directory). They get a new QEMU. In our tests, the Opengear unlocked its disk as before, but if it ever can't, you may need the backup to go back to 0.4.0. Otherwise, OM2200 VMs need no changes.

**Coming from a version before 0.4.0?** Then please read "Before you upgrade" in the [notes of 0.4.0](https://github.com/philsphicas/ogvm/releases/tag/v0.4.0) first.

## 0.4.0

**Trying out an Opengear now takes one command.** In the folder with the firmware, run this with the name of your file:

```sh
docker run -d --name og1 -p 8443:443 -p 2222:22 --device /dev/kvm \
  -v ./OM22xx-26.11.1-production-signed.raucb:/firmware.raucb:ro \
  ghcr.io/philsphicas/ogvm:0.4.0
```

After about 3 minutes (longer on a busy computer), the web GUI is at `https://localhost:8443`, and `ssh -p 2222 root@localhost` works too. Sign in as `root` with the password `default`, and the Opengear asks you for a new one. Until then, anyone who can reach your computer can sign in like this too; the [quick start](https://github.com/philsphicas/ogvm/blob/v0.4.0/README.md#quick-start) says how to prevent that.

ogvm now offers the web GUI and SSH on ports 443 and 22 of the container, so `-p` is enough to reach them. `OGVM_FIRMWARE` and `OGVM_MODEL` are no longer needed: ogvm finds the firmware at `/firmware.raucb` or in the folder `/firmware`, and creates the largest model for it, here an OM2248-10G. With a CM81xx file, you get a CM8148-10G and can leave out `--device /dev/kvm`.

**A new Opengear now stays as it comes from the factory,** except for what you set. Until now, ogvm changed root's password to `Opengear1` and set a hostname. Now, as on a physical Opengear, you sign in with the factory password and have to choose a new one at once, so the publicly known password doesn't stay in use. You can set the password, hostname, static addresses and startup config independently of each other, so a startup config no longer needs a password. The Opengear gets them from a virtual USB stick, which is [Opengear's own way](https://resources.opengear.com/om/manuals/24.11.3/Content/Initial_Provisioning_via_USB_Key.htm) of setting up a new device. See [First boot](https://github.com/philsphicas/ogvm/blob/v0.4.0/README.md#first-boot).

**Deleting a container now deletes the Opengear in it,** unless you keep it in a volume or folder, usually mounted at `/data`. Until now, Docker put the Opengear into a volume with a random name, which stayed behind. Stopping and starting the container still keeps it. See [Keeping a VM](https://github.com/philsphicas/ogvm/blob/v0.4.0/README.md#keeping-a-vm).

**ogvm now comes only as a container image,** no longer also as a separate program.

### Also new

- You can try out your own setup script for a new Opengear, as you would on a physical one: mount a folder with the files for the USB stick at `/usb`. ogvm can't tell when your script has finished, so wait for it before you sign in, even if the web GUI answers and ogvm already says how to sign in. Keep the ports private until the password is changed. See [Your own USB stick](https://github.com/philsphicas/ogvm/blob/v0.4.0/README.md#your-own-usb-stick).
- The README shows how to build an image with a VM that has already finished its first boot. In a test with an OM2248-10G, the web GUI of a container from such an image answered after about 70 seconds instead of about 3 minutes. These containers don't need the firmware file. See [Golden images](https://github.com/philsphicas/ogvm/blob/v0.4.0/README.md#golden-images).
- You can mount an image that holds only the firmware, without building anything. This worked with Docker Engine 29, but not with 27. See [Mounting an image directly](https://github.com/philsphicas/ogvm/blob/v0.4.0/README.md#mounting-an-image-directly).

### Fixed

- If a new Opengear was stopped during its first boot, it could get stuck and restart again and again. A VM created with 0.4.0 starts over from scratch instead if it was stopped before its first login prompt or during ogvm's setup ([#106](https://github.com/philsphicas/ogvm/pull/106)).

### Before you upgrade

**Coming from a version before 0.3.0?** Then please read "Before you upgrade" in the [notes of 0.3.0](https://github.com/philsphicas/ogvm/releases/tag/v0.3.0) first.

**Existing VMs keep their settings.** But if the first setup of a VM isn't finished yet, for example because it was interrupted, finish it with your old version before you upgrade.

**New VMs no longer get the password `Opengear1`, or a hostname from their container or containerlab node.** If your labs or scripts rely on that, set `OGVM_ROOT_PASSWORD` or `OGVM_HOSTNAME`. Also:

- **Scripts that wait for a new VM:** if you set nothing for its first boot, `provisioning_state` never becomes `complete`, which the README of 0.3.2 suggested waiting for. [Wait for `login`](https://github.com/philsphicas/ogvm/blob/v0.4.0/README.md#waiting-for-a-vm) instead, for example with `docker exec og1 ogvm show --json | jq -se 'any(.login and .provisioning_state != "failed")'`. If `provisioning_state` is `failed`, stop waiting: then ogvm only offers the console.
- **An empty `OGVM_ROOT_PASSWORD=`** no longer turns off the other settings.
- **If the setup fails,** fix the cause and create a new VM. Restarting the old one no longer repeats the setup, even with a corrected startup config.

**Labs in containerlab need no other changes,** as long as their nodes run privileged and as root, which is containerlab's default. All ports of an Opengear stay free for its cables, and you reach it as before. Our example labs no longer mount a folder at `/data`, so `containerlab destroy` deletes their Opengears.

**All other containers now offer the web GUI and SSH on their ports 443 and 22,** also for an existing VM, unless you run them without `--user` and with either `--privileged` or both `NET_ADMIN` and `/dev/net/tun`. Other containers on the same Docker network can reach these ports even without `-p`. So if the root password is still `Opengear1` or `default`, change it before you upgrade. New VMs have the password `default` until someone changes it, unless you set another one.

**Scripts that check a lab cable** should test `wired` too, because the private network for the web GUI also counts as `linked`.

Whether your VM continues in a new container depends on how you ran it (if you have set `OGVM_DIR`, that folder counts instead of `/data`):

- **With a volume or folder at `/data`:** it continues, as before, if the new container has the same mounts.
- **With `docker run`, but nothing mounted at `/data`:** a new container gets a new VM, as before. To keep the old VM, [copy it out of its container](https://github.com/philsphicas/ogvm/blob/v0.4.0/README.md#keeping-a-vm) before you delete that.
- **With Docker Compose, but nothing mounted at `/data`:** until now, Compose passed the VM on when it replaced the container. With 0.4.0, the new container gets a new VM. So before you change the version, copy the old VM in the same way into a folder next to your `compose.yaml` (`docker compose ps -a` shows the container's name), and add it to the service's `volumes`, for example `./og1-data:/data`. Without a mount, `docker compose up -d` deletes the VM for good whenever it replaces a container of 0.4.0, for example after a change to `OGVM_MEMORY`.
- **With the separate program:** run the container image with the VM's folder at `/data`. The folder and everything in it must belong to UID 1000. To keep using its serial ports there, add `-e OGVM_CONSOLES=/data/consoles`. To reach the web GUI and SSH, use `-p 127.0.0.1:8443:443 -p 127.0.0.1:2222:22` instead of `OGVM_NETn_LINK`. The Opengear itself can't reach anything that way; for that and for other links, see [Links in the container](https://github.com/philsphicas/ogvm/blob/v0.4.0/README.md#links-in-the-container).

**If you have already upgraded and got a new VM,** the old one is probably still in one of the volumes that `docker volume ls -f dangling=true` lists (`docker volume prune` would delete it). `docker run --rm -v NAME:/data ghcr.io/philsphicas/ogvm:0.4.0 show` tells you which VM a volume holds, and a new container with `-v NAME:/data` continues it. If you had set `OGVM_DIR` to a folder under `/data`, both commands need it too (`-e OGVM_DIR=...`), or they don't find the VM.

**Going back to 0.3.2:** a VM in a volume or folder continues if the container of 0.3.2 has the same mounts and settings. A VM created with 0.4.0 can go back once ogvm has said how to sign in, but not if its setup failed. If 0.4.0 keeps the VM in its container, [copy it out](https://github.com/philsphicas/ogvm/blob/v0.4.0/README.md#keeping-a-vm) first. If the root password is still `default`, change it before you go back: 0.3.2 can say that it's set even then.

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
