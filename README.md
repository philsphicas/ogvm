# ogvm

Run Opengear console servers as VMs from unmodified, signed firmware. One container is
one Opengear.

This repository never contains Opengear firmware; you supply your own bundle (`.raucb`).

Not affiliated with or endorsed by Opengear. Opengear is a trademark of its owner.

## Quick start

You need:

- an x86-64 computer with Docker on Linux, or in WSL 2 on Windows (run the commands in its
  Linux shell)
- KVM (`/dev/kvm`); without it, start with the CM8148-10G below
- 4 CPUs and 8 GiB of memory to spare
- about 4 GiB of free disk space to start with, for ogvm's image and for creating the
  Opengear, whose disk then takes about 2 GiB and grows as the Opengear writes to it, up to
  64 GiB (29.18 GiB on a CM8100). If the host's disk fills up, the Opengear pauses, and
  ogvm says so in its log and in `ogvm show`; once 1 GiB is free on that disk again, ogvm
  lets the Opengear go on within about a minute, and nothing it was writing to its disk is
  lost. A CM8100's clock then lags by the length of the pause, and an OM2200's may, until NTP
  corrects it or the container is restarted.
- the firmware, such as `OM22xx-26.11.1-production-signed.raucb`, from Opengear's customer
  portal (which needs a login)

In the folder with the firmware, run this, with your bundle's file name:

```sh
docker run -d --name og1 -p 8443:443 -p 2222:22 --device /dev/kvm \
  -v ./OM22xx-26.11.1-production-signed.raucb:/firmware.raucb:ro \
  ghcr.io/philsphicas/ogvm:0.6.0
```

ogvm checks the firmware's signature, creates an OM2248-10G from it and boots it. After
about 3 minutes (longer on a busy computer), `docker logs -f og1` ends with this line
(Ctrl+C ends `docker logs`, not the Opengear):

```
ogvm: web GUI: HTTPS on container port 443 and SSH on container port 22 via net3; sign in as root (if you haven't changed the password yet, use default and choose a new one when prompted)
```

Open <https://localhost:8443> (from Windows too, with WSL 2), accept the warning about the
Opengear's own certificate, and sign in as `root` with the password `default`. The Opengear
then asks you to choose a new password. For SSH: `ssh -p 2222 root@localhost`.

**Keep others out.** Anyone who can reach this computer can reach these ports, and sign in
with `default` until you change it. To publish them on this computer only, write
`-p 127.0.0.1:8443:443 -p 127.0.0.1:2222:22` instead (before Docker 28, others on the
same network can still reach them). Or have ogvm set a password of your own before it
opens the ports: add `-e OGVM_ROOT_PASSWORD='...'` before the image name.

**Stop and start:**

```sh
docker stop og1    # stops the Opengear like a power cut; its VM is kept in the container
docker start og1   # boots it again; allow a minute or two for the web GUI
```

To keep a VM beyond its container, such as to move it to a newer ogvm, add
`-v og1-data:/data` when you create it. Without that, you can still copy the VM out of the
stopped container before you delete it (see [Keeping a VM](#keeping-a-vm)).

**Delete it** when you're done, with the VM in it (a VM in a volume stays):

```sh
docker rm -f og1
```

**A CM8148-10G** comes from a CM81xx bundle. It is emulated, so it needs no `/dev/kvm`, only
2 CPUs and 2 GiB of memory. Allow 3 to 4 minutes for the first start, longer on a busy
computer:

```sh
docker run -d --name cm1 -p 8444:443 -p 2223:22 \
  -v ./CM81xx-26.11.1-production-signed.raucb:/firmware.raucb:ro \
  ghcr.io/philsphicas/ogvm:0.6.0
```

Then open <https://localhost:8444> or run `ssh -p 2223 root@localhost`. The rest is like
`og1`.

For another model, such as an OM2216, add `-e OGVM_MODEL=OM2216` (see [Models](#models)).
To have a new Opengear configured as it first boots, give it a startup config with
`OGVM_STARTUP_CONFIG` (see [Startup config](#startup-config)).

## Status

Work in progress. This version runs the OM2200 models (x86, under KVM) and the CM8100-10G
models (32-bit ARM, emulated; see [CM8100](#cm8100)), as listed in [Models](#models).
Use `docker run -p` for the [web GUI and SSH](#web-gui-and-ssh), or wire the Opengear's
[network ports](#network-ports) to the container's interfaces `net1`-`netN` in a lab.
The serial ports listen on Unix sockets, which a patch panel cables to other
consoles (see [Serial ports](#serial-ports)).
Their firmware upgrades itself as on hardware (see [Firmware upgrades](#firmware-upgrades)).

## Models

| Models | Serial ports | Network ports | Factory static address on |
|---|---|---|---|
| OM2216, OM2232, OM2248 | 16, 32, 48 | `net1`, `net2`: 1G copper/SFP | `net1` |
| OM2248-10G | 48 | `net1`, `net2`: 10G SFP+; `net3`: 1G copper | `net3` |
| CM8116-10G, CM8132-10G, CM8148-10G | 16, 32, 48 | `net1`, `net2`: 10G SFP+ (switch ports); `net3`, `net4`: 1G copper | `net3` |

Each also comes with the hardware's ordering suffixes: the OM2200 models with `-US`, `-L`,
`-LSP`, `-DDC`, `-DDC-L` or `-DDC-LSP` (as in `OM2248-10G-DDC-L`), the CM8100 models with
`-US`, `-C`, `-LSP`, `-DDC` or `-DDC-LSP`, and the CM8116-10G and CM8148-10G also with
`-USB` or `-USB-LSP`: 50 SKUs in all. The firmware gets the SKU in full, as on hardware, so
configuration exports name it as a real unit's do.

- `-L` (OM2200) and `-C` (CM8100): a cellular modem, which isn't emulated. The firmware
  waits five minutes for it on first boot.
- `-USB`: eight more USB console ports, which the firmware lists but which aren't emulated,
  like the two front ones that every model lists.
- `-US`, `-DDC` and `-LSP` (power cords, power supplies and an ordering code): as the model
  without them.

Not supported: the OM2224-24E (its 24-port switch isn't emulated), the CM8196-10G (96 serial
ports), and the CM8116, CM8132 and CM8148 without `-10G` (another board).

## Firmware

ogvm never contains firmware: you supply an Opengear firmware bundle (`.raucb`), from
Opengear's customer portal (which needs a login). One bundle serves
every model of its platform. ogvm verifies the bundle (its pinned signer, its platform and,
on CM8100, that it has the ogvm kernel for the firmware's kernel) when it creates a VM, the
only time it needs it, and fails clearly if it can't use it.

| Platform | Firmware | Kernel |
|---|---|---|
| OM2200 (`OM22xx-*.raucb`) | 22.11.0, 25.11.9, 26.08.2, 26.11.1 tested | the firmware's own |
| CM8100 (`CM81xx-*.raucb`) | 25.11.9, 26.08.2, 26.11.0, 26.11.1 | the ogvm kernel for the firmware's: `6.6.84-og`, `6.6.142-og`, `6.18.33-og`, `6.18.57-og` |

An OM2200 boots the firmware's own kernel, so other versions should work too. A CM8100
needs an ogvm kernel for the firmware kernel's release (see [CM8100](#cm8100)); ogvm names
the releases it has when a bundle's kernel isn't one of them.

The simplest way is to mount the bundle at `/firmware.raucb`, read-only:

```sh
docker run -d --name og1 --device /dev/kvm \
  -v ./OM22xx-26.11.1-production-signed.raucb:/firmware.raucb:ro \
  ghcr.io/philsphicas/ogvm:VERSION
```

Here and below, `VERSION` is a version of ogvm, such as `0.6.0`, not of the firmware (see
[Releases](#releases)).

Without `OGVM_MODEL`, ogvm creates the largest model of the bundle's platform and says so
in its log: here an OM2248-10G, and from a CM81xx bundle a CM8148-10G, which needs no
`/dev/kvm`. Set `OGVM_MODEL` for another model (see [Models](#models)).

### Where ogvm looks

When it creates a VM, ogvm takes the bundle from the first of these places that is there:

1. `OGVM_FIRMWARE`, a bundle or a folder holding one
2. the image's own bundle, `/usr/share/ogvm-firmware/firmware.raucb` (see
   [An image with the bundle in it](#an-image-with-the-bundle-in-it))
3. `/firmware.raucb`
4. the folder `/firmware`

In a folder, ogvm takes the one `.raucb` file, also from a subfolder, and ignores hidden
files and folders; if there is none, or more than one, it says what is there. In an image
with its own bundle, the other places may only hold the same bundle. Once the VM exists,
ogvm no longer needs the bundle and doesn't look for it; it only checks that
`OGVM_FIRMWARE`, if set, names the bundle the VM was created from.

ogvm runs as UID 1000, so that user must be able to read the bundle, such as after
`chmod a+r` (`a+rx` for a folder). Where the file named with `-v` isn't there, Docker
creates an empty folder of that name on the host, owned by root, and mounts it: ogvm then
says that the path is probably wrong. And `-v` takes a name without a `/` for a volume:
write `./FILE.raucb` for a file in the current folder.

### An image with the bundle in it

A firmware image is an ogvm image with the bundle at
`/usr/share/ogvm-firmware/firmware.raucb`, readable by all. A container of it needs no
mount and no variables:

```sh
docker run -d --name og1 ogvm-cm8100:26.11.1-ogvmVERSION
```

creates a CM8148-10G (an OM2200 also needs `--device /dev/kvm`). A firmware image holds
proprietary firmware: never push it to a public registry.

To build one from a bundle on disk, with this repository:

```sh
make firmware-image BUNDLE=/path/to/CM81xx-26.11.1-production-signed.raucb \
  BASE=ghcr.io/philsphicas/ogvm:VERSION      # BASE defaults to ogvm:dev (make image)
```

builds `ogvm-cm8100:26.11.1-ogvmVERSION` (and `ogvm-cm8100:26.11.1`), and pushes nothing.

Elsewhere, such as in a pipeline that pushes the image to a private registry, nothing from
this repository is needed. With the bundle beside it, this Dockerfile is the whole build,
for plain `docker build`, `az acr build`, Azure Pipelines' Docker task or
`docker/build-push-action`:

```dockerfile
FROM ghcr.io/philsphicas/ogvm:VERSION
COPY --chmod=0444 CM81xx-26.11.1-production-signed.raucb /usr/share/ogvm-firmware/firmware.raucb
```

Where the bundle comes in an image that holds nothing but the bundle, copy it from there
(adjust `/*.raucb` to where that image keeps it; it must match exactly one file):

```dockerfile
FROM registry.example.com/firmware/cm81xx:26.11.1 AS firmware
FROM ghcr.io/philsphicas/ogvm:VERSION
COPY --from=firmware --chmod=0444 /*.raucb /usr/share/ogvm-firmware/firmware.raucb
```

Name the image `ogvm-PLATFORM:FIRMWARE-ogvmVERSION`, as `make firmware-image` does, with
the platform (`om2200` or `cm8100`) and the firmware's version from the bundle's manifest
(`unsquashfs -cat BUNDLE manifest.raucm`). The examples in
[`examples/pipelines/`](examples/pipelines) fetch a bundle from Azure Storage, build the
image and push it to an Azure Container Registry, from GitHub Actions or Azure Pipelines.

To use an image from a private Azure Container Registry in containerlab, which pulls with
the Docker daemon's credentials, log in first:

```sh
az acr login --name REGISTRY          # or docker login REGISTRY.azurecr.io
```

and give the node `image: REGISTRY.azurecr.io/ogvm-cm8100:26.11.1-ogvmVERSION`, without
the bundle's bind.

### Mounting an image directly

An image that holds the bundle, readable by all users, can also be mounted at `/firmware`,
without building anything. `docker run` doesn't pull such an image, so pull it first:

```sh
docker pull registry.example.com/firmware/cm81xx:26.11.1
docker run -d --name og1 \
  --mount type=image,source=registry.example.com/firmware/cm81xx:26.11.1,target=/firmware \
  ghcr.io/philsphicas/ogvm:VERSION
```

This needs a Docker Engine that can mount images (`--mount type=image`): it worked with
Docker Engine 29.10.2, and 27.5.1 refuses it (`mount type unknown`).

## Commands

The container starts with `ogvm run`. Use `docker exec` for the other commands, such as
`docker exec -it og1 ogvm console` or `docker exec og1 ogvm show`. Each takes the VM
directory as an optional argument, `DIR`, which defaults to `OGVM_DIR`, else `/data`.

| Command | |
|---|---|
| `ogvm run [DIR]` | Runs the VM in the foreground. An empty `DIR` is first prepared from a firmware bundle (see [Firmware](#firmware)). |
| `ogvm console [DIR]` | Attaches to the Opengear's console. Ctrl+] detaches. |
| `ogvm show [DIR]` | Shows what the VM is and its last observed state. |
| `ogvm show --json [DIR]` | Prints the runner's status snapshot, `status.json` (see [Waiting for a VM](#waiting-for-a-vm)). |

## Configuration

Configuration is environment variables only. Unknown `OGVM_*` variables are reported,
with a suggestion when one is a likely typo.

| Variable | |
|---|---|
| `OGVM_MODEL` | The model of a new VM, such as `OM2248-10G` or `CM8148-10G` (see [Models](#models)); default the largest for the bundle's platform, the OM2248-10G or the CM8148-10G. |
| `OGVM_FIRMWARE` | The firmware bundle of a new VM, or a folder holding it; default the image's own, else the one at `/firmware.raucb` or in `/firmware` (see [Where ogvm looks](#where-ogvm-looks)). Later runs check that it is the VM's bundle. |
| `OGVM_ROOT_PASSWORD` | Set root's password on first boot. Unset or empty leaves the factory password, `default`, which the Opengear asks you to change at first login. |
| `OGVM_NETn_ADDR` | A static IPv4 address, with its prefix length, that first boot gives port `netn`, such as `10.0.1.2/30`; see [Static addresses](#static-addresses). |
| `OGVM_NETn_GATEWAY` | A gateway for that address, such as `10.0.1.1`. At most one port has one. |
| `OGVM_HOSTNAME` | Set the Opengear's hostname on first boot. Unset or empty leaves the factory hostname. |
| `OGVM_STARTUP_CONFIG` | A startup config, in the format of `ogcli export`, that first boot applies last: the path of a file, or, if the value has a line break, the config itself; see [Startup config](#startup-config). |
| `OGVM_CPUS` | vCPUs for this run; default those the VM was created with, and at creation the model's: 4 on OM2200 (1-16), 2 on CM8100 (1-8). See below for VMs where they are fixed. |
| `OGVM_MEMORY` | Memory in MiB for this run; default that the VM was created with, and at creation the model's: 8192 on OM2200 (2048-32768), 2048 on CM8100 (1024-3072). |
| `OGVM_GOLDEN_MAKE` | `1` to make a golden image in an empty directory: a VM in its factory state, which ogvm powers off at its first login prompt and never runs again. It provisions nothing, so `OGVM_ROOT_PASSWORD` (other than empty), `OGVM_HOSTNAME`, `OGVM_NETn_ADDR`, `_GATEWAY` and `OGVM_STARTUP_CONFIG` are refused. |
| `OGVM_GOLDEN` | The absolute path of a golden image (made with `OGVM_GOLDEN_MAKE`, typically mounted read-only), to create the VM in an empty directory as its clone: its disk is an overlay on the golden image's, so the golden image must stay at that path, unchanged, for as long as the clone exists. The clone has the golden image's model and firmware (`OGVM_MODEL` and `OGVM_FIRMWARE` may only repeat them; in a firmware image, it must be of the image's bundle), starts with its CPUs and memory, and has its own instance ID, so its own MAC addresses and serial number; a clone of an OM2200 golden image on the legacy BIOS keeps its serial number, CPUs and memory, which its disk encryption keys are sealed to (see [Golden images](#golden-images)). Every new clone gets its own SSH keys, HTTPS certificate and machine ID, even without first-boot settings. |
| `OGVM_DIR` | The VM directory. |
| `OGVM_CONSOLES` | The directory for `console.sock` and the serial ports' `port01.sock` to `port48.sock`; default `/consoles/NODE` if the container has a `/consoles` (the image has none, so it is a mount of the lab's consoles directory, or of `/consoles/NODE` itself), else `DIR/consoles`. |
| `OGVM_ASSETS` | The asset store (see [In the container](#in-the-container)); default `/usr/share/ogvm`. |

### First boot

By default ogvm leaves the Opengear as it comes from the factory. Set just what you
want to change. For example, `-e OGVM_HOSTNAME=og1` sets the hostname without changing
the password. `OGVM_ROOT_PASSWORD=` does **not** turn off other settings.

For a new VM with settings, or a new clone, ogvm waits for the first login prompt
and plugs in a temporary, read-only USB stick. While ogvm holds the console and
keeps the published ports closed, the Opengear runs the script on the stick. It
applies the root password, static addresses and hostname you supplied, then the
[startup config](#startup-config), which takes precedence. ogvm unplugs the stick
and deletes its copy. Later starts keep the Opengear's configuration, even if you
change those environment variables.

To try your own setup script instead, [mount a folder at `/usb`](#your-own-usb-stick).

Only root on the Opengear can read the setup stick. It carries a hash of
`OGVM_ROOT_PASSWORD`, not the password itself. People who can inspect the Docker
container can still read its environment. Treat the startup config and the VM
directory as private, too.

If the Opengear restarts before ogvm plugs in the stick, it keeps its progress.
If it restarts during setup, or you stop the container before setup finishes,
ogvm starts over on a fresh disk with the same instance ID and the original settings.
A new VM without settings starts over the same way if you stop the container before
its first login prompt: the firmware cannot finish setting up its configuration if
it was stopped in the middle. Either VM also starts over once by itself if the
Opengear restarts three times in a row before its first login prompt. Starting over
discards anything changed on the old disk, for example over a lab link. So before you
change anything, wait until ogvm says how to sign in, in its log or
[in `status.json`](#waiting-for-a-vm).

On a busy host, the Opengear may take a while to run the script, so the script gives
itself and the Opengear's configuration service about ten times the default CPU weight.
ogvm logs a warning after two minutes and waits up to ten minutes for the script to
start. Firmware before version 26 can miss the stick while the Opengear is busy, as a
clone is during its first boot. With that firmware, ogvm plugs the stick in again every
two minutes until the script has started.

If setup **fails**, `docker logs` and `ogvm show` say why. The VM keeps
running if the Opengear reports an error. If no result comes back in time, ogvm
restarts the Opengear without the stick to stop any script still running. Either way,
you can use the [console](#the-console), but ogvm doesn't open the web and SSH ports or
retry a partly applied configuration. [Create a new VM](#keeping-a-vm) after correcting
the settings, or with CPU to spare if setup timed out or the Opengear reported an empty
error (`error={}`).

VMs that finished setup with 0.3.2 keep their settings. Finish an interrupted 0.3.2
setup with that version before upgrading, or create a new VM. A VM made with this
version can run on 0.3.2 again once it has finished setup or, without settings,
reached its first login prompt. A CM8100 VM with a 29.18 GiB disk can't: 0.4.0 and
older refuse it (see [CM8100](#cm8100)).

### CPUs and memory

Leave the host CPU to spare for the first boot. The firmware restarts when one of the
services that set up its configuration takes longer than its time limit, 2 to 10 minutes,
as on a slow host or with many VMs booting at once. It may then leave its configuration
half made, so that every boot ends the same way. ogvm starts it again. After the third
restart in a row, it starts the first boot over once on a fresh disk, and after three
more it gives up: then give the VM more CPUs, or start fewer at the same time. Starting
the container again starts the first boot over on a fresh disk.

VMs start fastest if the host can give them their memory in huge pages, which
`echo madvise | sudo tee /sys/kernel/mm/transparent_hugepage/enabled` on the host allows
(`always` does, too). Some container images set this to `never` for the whole host when
they start, so check it again afterwards. With `never`, ogvm's QEMU still gets huge pages,
but only some time after the VM has started. That takes Linux 6.1 or later, and doesn't
happen while the host merges equal memory pages (KSM). To turn it off, start the container
with `-e QEMU_HUGE_PAGES=host`.

`OGVM_CPUS` and `OGVM_MEMORY` apply to each run; a run without them uses the values the VM
was created with, which `vm.json` records. `ogvm show` gives both. Until ogvm adopted the
normalized OM2200 BIOS (see [The OM2200 BIOS](#the-om2200-bios)), every VM's were fixed at
creation, a CM8100's only for consistency, since nothing it boots measures them.

Legacy BIOS: an OM2200 VM on the legacy BIOS cannot change them. Its firmware sealed its
disk keys to the TPM against measurements that include the CPU count and memory size, so
it cannot boot with others: on later runs, leave them unset (or set them to the recorded
values); a different value is an error, and `ogvm show` says "fixed at creation (legacy
BIOS)". This goes when the legacy BIOS does.

A VM directory made by a build of ogvm before v0.1.0 is refused: recreate it. An ogvm that
predates startup configs or golden images refuses a VM directory whose `vm.json` this
version has written. v0.2.0, which reads it, required the exact QEMU build and CM8100
kernels recorded in `vm.json`: once this version has booted a VM on others, v0.2.0 refuses
it unless its asset store has them ("this VM needs an ogvm whose asset store has it").

## Web GUI and SSH

To try the Opengear, put `-p 8443:443 -p 2222:22` before the image name in `docker run`.
Watch `docker logs -f og1` for the line with the container ports and login, or run
`docker exec og1 ogvm show`. Open [https://localhost:8443](https://localhost:8443)
(expect a warning about the Opengear's own certificate) or run `ssh -p 2222 root@localhost`.
Sign in as **`root` with password `default`** and choose a new password when asked,
unless you set one with `OGVM_ROOT_PASSWORD` or in a startup config.

On first boot, ogvm waits for the Opengear's login prompt and for its own
[setup](#first-boot) to finish before it opens the ports and announces the
login. It doesn't wait for a [script of yours](#your-own-usb-stick).
On later boots, forwarding starts right away, even if the console no
longer shows a login prompt. Allow time for the Opengear to boot. Making a
golden image opens neither port.

Only give people you trust access to these ports. Docker publishes them on all host
interfaces by default. To publish only on localhost, use
`-p 127.0.0.1:8443:443 -p 127.0.0.1:2222:22` instead (before Docker 28, hosts on the same
network segment can still reach those). Other containers on the same
Docker network can still connect directly to ports 443 and 22, even without `-p`.
With `--network host`, ogvm tries to open the host's own ports 443 and 22, which must
be free and available to unprivileged processes. If ogvm can't open a port, it logs
why and the VM still runs.

ogvm connects the model's last port (`net2`, `net3` or `net4`) to a private network
and forwards HTTPS and SSH to its DHCP address. The other ports have no link. The
private network gives the Opengear no gateway, DNS or way out to the host, other
containers or the internet. Keep that port and DHCP enabled in the Opengear: turning
either off leaves only the [console](#the-console).

A static address set with `OGVM_NETn_ADDR` leaves DHCP on. ogvm picks a private network
that avoids those addresses and their gateways. If you set addresses in the Opengear
or a [startup config](#startup-config), leave that network clear (`ogvm show` lists it).

HTTPS and SSH share a limit of 64 connections, which one client can use up. The
Opengear sees everyone who connects this way as one address. **Three wrong passwords
in a minute lock everyone using these ports out for a minute.**

If the container can [wire links](#links-in-the-container), as with `--privileged`,
ogvm leaves **every** port for the lab, even before the first link arrives. It doesn't
listen on 443 or 22, so `-p` won't work. Use the Opengear's addresses on those links
instead, or omit `--privileged` and `--cap-add NET_ADMIN` to try it with `-p`.

## Network ports

Every port of the model always exists in the VM, as on the hardware. A port without a
link has no carrier. Port numbers are checked against the model.

| Models | Ports |
|---|---|
| OM2216, OM2232, OM2248 | `net1`, `net2`: 1G copper/SFP |
| OM2248-10G | `net1`, `net2`: 10G SFP+; `net3`: 1G copper |
| CM8116-10G, CM8132-10G, CM8148-10G | `net1`, `net2`: 10G SFP+ (switch ports); `net3`, `net4`: 1G copper |

The private link for the [web GUI and SSH](#web-gui-and-ssh) gets carrier once first-boot
provisioning is done. Lab links get carrier as the guest starts, except when `OGVM_NETn_ADDR`
replaces the factory static address (192.168.0.1/24 on `net3`, or `net1` on models without
`net3`). That port stays down until setup succeeds, even across restarts if setup
failed, so the factory address never appears on its link. The firmware accepts
configuration on a port without carrier and applies its addresses once carrier comes
up. A port with carrier during
provisioning may drop its connection for a few seconds as the firmware reloads its
network configuration after the address and hostname steps.

### Static addresses

In its factory configuration, the Opengear runs DHCP and IPv6 autoconfiguration on every
port, and has the static address 192.168.0.1/24 on `net3` (on models with a `net3`; else
`net1`). `OGVM_NETn_ADDR` gives port `netn` a static IPv4 address during first-boot
provisioning, whether or not you set a password:

- On the factory-static port, it replaces the factory's static address, in the same
  connection. On any other port, it adds a static connection.
- DHCP, IPv6 autoconfiguration, other connections and firewall zones are left as they
  are. (`net1` and `net3` are in the `wan` zone, `net2` and `net4` in `lan`.)
- `OGVM_NETn_GATEWAY` needs `OGVM_NETn_ADDR` on the same port and must be another host in
  its prefix: the other address of a /31; a /32 cannot have one. At most one port has a
  gateway.

```yaml
      env:
        OGVM_NET3_ADDR: 10.0.1.2/30
        OGVM_NET3_GATEWAY: 10.0.1.1
```

Without `OGVM_NETn_ADDR` on the factory-static port, 192.168.0.1 appears on its link
as soon as it has carrier.

### Links in the container

The container's interface named after a port, such as the containerlab endpoint
`og1:net2`, is that port's link. ogvm joins it to the port's TAP with `tc` mirred
redirects both ways, so every frame passes unchanged, LLDP, STP and LACP included. It
watches the container's interfaces throughout: a link present at start, added later, or
removed and added again is wired; when the link's peer goes down, so does the port's
carrier. The TAP takes the link's MTU. The container's own network stack is kept off
both (no IPv6 addresses), and `eth0`, the container's management interface, is never
connected to the VM. Other interfaces are reported as not connected.

Wiring needs `--cap-add NET_ADMIN` and `--device /dev/net/tun`, and `ogvm run` starting as
root (the image's default): its root process stays to wire links as they come and go,
while the VM runs unprivileged. Without either, or with a non-root `--user`, ogvm uses
the last port for the [web GUI and SSH](#web-gui-and-ssh) instead. If a link appears,
ogvm tells you how to recreate the container to wire it.

In containerlab, with the node as in [In containerlab](#in-containerlab):

```yaml
  nodes:
    og1:
      # ... as in "In containerlab"
      devices: [/dev/kvm, /dev/net/tun]
      cap-add: [NET_ADMIN]
    host1:
      kind: linux
      image: alpine
  links:
    - endpoints: ["og1:net3", "host1:eth1"]
```

### How the firmware uses its ports

Observed on an OM2248-10G with firmware 25.11.9; on a CM8148-10G with firmware 26.11.0,
the default routes' metrics and the reachability below were checked, and match.

**Routing.** For each port `netn` with a gateway, the firmware installs a default route:
with metric 110000000+n for a static gateway (`OGVM_NETn_GATEWAY`), 111000000+n for one
learned by DHCP. So a static gateway wins over any DHCP default, and among DHCP defaults
the lowest-numbered port's wins. This holds at boot, across DHCP renewals and after a
reboot. When the port with the static gateway lost carrier, its address and routes were
withdrawn and the best DHCP default took over; they returned with the carrier. The firmware also keeps a routing table
per port, selected by firewall mark.

**Reachability.** SSH (22) and HTTPS (443) answer on every port, in both firewall zones,
at static and DHCP addresses alike; HTTP (80) does not.

**LLDP.** The firmware's LLDP service is off by default (`ogcli update services/lldp
enabled=true` turns it on). LLDP frames pass the container's links both ways.

**A temporary `eth0`.** When an OM2200 boots firmware 26.08.2 or 26.11.1 for the first time,
in a new VM or after an upgrade, the guest has one more interface, `eth0`, which leads
nowhere. This firmware asks for the MAC address of `eth0` thousands of times while it sets up
its ports. If there is no such interface, the guest's kernel starts `modprobe` twice each
time, and that boot takes about twice as long, or even longer than the firmware
[allows](#cpus-and-memory). After an upgrade, the Opengear would then go back to the old
firmware. The firmware doesn't configure the interface. It stays until the VM is restarted or
reboots; from then on, the guest only has its own ports. VMs with other firmware versions
don't get it, and neither does a new clone, as its firmware has already booted in the golden
image.

## Startup config

`OGVM_STARTUP_CONFIG` configures the Opengear on its first boot with its own format, as
containerlab's `startup-config` does for other kinds: a script of `ogcli` commands such
as `ogcli export` writes. The Opengear applies it with `ogcli import` after any other
[first-boot settings](#first-boot). It works on its own, too.

Its value is the path of a file, bind-mounted into the container, or, if it has a line
break, the config itself, as a YAML block gives:

```yaml
      env:
        OGVM_STARTUP_CONFIG: /startup-config.cfg
      binds:
        - startup-config.cfg:/startup-config.cfg:ro
```

```yaml
      env:
        OGVM_STARTUP_CONFIG: |
          ogcli update services/lldp <<'END'
            enabled=true
          END
```

[`examples/containerlab/startup-config.cfg`](examples/containerlab/startup-config.cfg)
changes root's password, adds a user, gives `net1` a static address and turns LLDP on;
[`startup-config.clab.yml`](examples/containerlab/startup-config.clab.yml) is a lab that
uses it.

**The format** is what the firmware's `ogcli import` reads:

- Each command is `ogcli OPERATION ENTITY <<'END'`, its fields one per line, then `END`;
  `ogcli import` refuses one that gives its fields as arguments. `ogcli export` writes
  `merge` for lists, such as `users` and `conns`, and `replace` for single items, such as
  `services/lldp`; `update`, which sets only the fields given, and `create` work too.
  `ogcli help ENTITY` on the Opengear lists an entity's fields.
- A `merge` replaces the records with the same identifier (the user name for `users`,
  the name for `conns`) and adds the others; every field of a record must be given.
  The firmware names the connections it adds itself (`conn-9`), so a name only matches
  an existing connection, such as the factory's `default-conn-1` on the factory-static
  port; importing a `merge conns` that adds one twice is refused as a duplicate. Records
  not in the startup config are left as they are, so the addresses that `OGVM_NETn_ADDR`
  gave stay unless the startup config changes those connections.
- A header of `VERSION="..."` and `SKU="..."` lines, which `ogcli export` writes first,
  makes `ogcli import` refuse the config unless they name the firmware's version and the
  model. ogvm checks them as it creates the VM, before building its disk. Without
  them, `ogcli import` does not check the model and version.
- Lines starting with `#`, blank lines and CRLF line endings are fine.
- At most 1 MiB. ogvm copies the file as given to the setup stick, so keep passwords
  out of it, including its comments. Use `--secrets=obfuscate` and obfuscated secrets
  as in `ogcli export`. Give users' passwords as `hashed_password`, a SHA-512 crypt
  hash (`openssl passwd -6`).

Obfuscated secrets move between units: an OM2248-10G's export, with SNMP passwords and
communities and its HTTPS certificate's key obfuscated, applied as another VM's startup
config, gave that VM the same secrets in clear (`ogcli --secrets=cleartext get
services/snmpd`) and the same certificate. A whole export also carries the unit's
hostname (`system/admin_info`), which then replaces `OGVM_HOSTNAME`, and its root
password.

If the startup config sets root's password, use that password, not `OGVM_ROOT_PASSWORD`.
If neither sets it, use `default` and change it at first login. `ogvm show` reports the
SHA256 of the config applied.

If the firmware refuses the config, `docker logs` and `ogvm show` say why. The firmware's
errors quote the config, so ogvm leaves out what may be a password or a key, and says
where to look. For example, `record: line 2, near column 29; ...; see ogcli help users`
means the second line below the `ogcli` command for `users`. Fix the config and use an
empty VM directory. Restarting with a corrected file won't change the existing VM.

## Your own USB stick

Mount a folder or volume at `/usb`, for example `-v "$PWD/stick:/usb:ro"` in
`docker run`. The Opengear gets a writable USB stick with a copy of those files,
not a live view of the folder. By default, only root on the Opengear can access
the stick. Its writes survive a reboot of the Opengear but never go back to the
folder. Restarting the **container** makes a fresh copy.

To try [USB provisioning](https://resources.opengear.com/om/manuals/24.11.3/Content/Initial_Provisioning_via_USB_Key.htm)
on a new VM, put `manifest.og` and your script in the folder, just as you would on
a physical stick. For example, `script=start.sh` in `manifest.og` names `start.sh`
in that folder. The script can run `ogcli --no-color import ./startup.cfg` to set
root's password from a [startup config](#startup-config) on the stick. Use a hash:
the Opengear can print the script's commands on the console.

Only an unconfigured Opengear runs the script. **Wait for it to finish before
signing in.** Unlike [ogvm's setup](#first-boot), your script runs without ogvm
holding the console or waiting to open the published ports. Keep them private.

Firmware before version 26 often misses the stick, because it is still busy starting,
and then doesn't run the script. If the script hasn't started a few minutes after the
login prompt, sign in as root on the Opengear and run it by hand. For the example
above: `cd /run/media/sd* && bash start.sh`.

Use `manifest.og` **or** first-boot settings, not both. A new clone needs ogvm's
stick for its own keys, so it can't take your manifest. Nor can a VM whose setup
failed or was interrupted. Without a manifest, you can use `/usb` alongside
first-boot settings: ogvm plugs in your stick after it unplugs its own.
Leave `/usb` out when making a golden image.

ogvm plugs in the stick at the login prompt on each boot. On later boots, if the
console is disabled, it plugs it in after five minutes. Keep the USB folder
separate from the VM and console directories. It must be readable by the
[container user](#in-the-container), with regular files and directories only
(no symlinks), at most 16,384 entries and 1 GiB of files. The temporary stick
is a sparse 2 GiB ext4 image in the VM directory.

## Keeping a VM

ogvm keeps the VM in `/data` (or in `OGVM_DIR`, if set), and what is there decides how
long the VM lasts:

- **Nothing mounted at `/data`:** the VM is kept in the container. It lasts through
  `docker stop`, `docker start` and `docker restart`, and removing the container
  (`docker rm`, or `containerlab destroy`) deletes it. So does `docker compose up -d` when
  it replaces the container because the service has changed, even if only `OGVM_MEMORY` has.
  A new container starts a new VM.
- **A volume or a folder mounted at `/data`:** the VM is kept there, outside the
  container. A new container with the same mount continues the same VM, with the same
  identity, without repeating first-boot provisioning:

  ```sh
  docker run ... -v og1-data:/data ...           # a volume, which Docker creates
  docker run ... -v "$PWD/og1-data:/data" ...    # a folder
  ```

  ogvm runs the VM as UID 1000: a folder must be empty, or already belong to 1000 (see
  [In the container](#in-the-container)). For containerlab, see
  [In containerlab](#in-containerlab).

When ogvm creates a VM, it logs which of the two it is, and `ogvm show` says so after the
directory, if ogvm can tell (that needs Linux 5.8 or later on the host).

**Moving a VM to a newer ogvm.** Only a VM in a volume or folder can move, since a
container keeps the image it was created from. Remove the container, and create one from
the newer image with the same mount and settings:

```sh
docker stop og1 && docker rm og1
docker run -d --name og1 ... -v og1-data:/data ghcr.io/philsphicas/ogvm:NEWER
```

The VM keeps its identity, firmware and configuration, and runs on the newer ogvm's QEMU
and kernels (see [In the container](#in-the-container)). A clone also needs its golden
image in the new container, unchanged and at the same path, such as from the same mount
(see [Golden images](#golden-images)), and so does a clone copied out of its container
as below.

**Getting a VM out of its container.** A VM created without a mount can still be kept,
while its container exists: copy `/data` out of the stopped container into a new folder,
and continue the VM in a new container with the folder mounted. (A container created with
`--rm` goes as it stops, and its VM with it.)

```sh
docker stop og1 && mkdir og1-data && docker cp og1:/data/. og1-data && test -f og1-data/vm.json && docker rm og1
```

Each command runs only if the one before it succeeded: `mkdir` stops there if the folder
exists, so the copy can't land on another VM, and the old container goes only once the copy
holds the VM (`vm.json`). For a container created with `OGVM_DIR`, the VM is in that
directory instead: copy it instead of `/data`, and give the new container the same
`OGVM_DIR`, with the folder mounted there. If all five succeeded, continue the VM in a new
container:

```sh
sudo chown -R 1000:1000 og1-data     # unless `id -u` says 1000 and you didn't use sudo
docker run -d --name og1 ... -v "$PWD/og1-data:/data" ...
```

`docker cp` gives the files it copies to whoever runs it, and ogvm needs them to belong to
UID 1000.

## The VM directory

| Entry | |
|---|---|
| `vm.json` | The VM's identity (model, firmware, instance ID, which sets the serial number and MAC addresses), its CPUs and memory at creation, its BIOS (OM2200), the QEMU build and CM8100 kernels it last used, and first-boot provisioning progress. Written by ogvm; not configuration. |
| `disk.qcow2`, `tpm/` | The disk and the software TPM's state, which belong together: the firmware seals its disk keys to the TPM. Once the TPM has made its state (recorded in `vm.json`), ogvm refuses to run the VM without it, before touching the disk. To back up or restore a VM, stop it and copy the whole directory; for a clone, whose disk is an overlay on its golden image's, keep the golden image too, at the same path and with its disk's modification time (as `cp -a` does). |
| `logs/` | Each boot's serial console log and QEMU log (QEMU's and the software TPM's output), for the last ten boots. A log that reaches its limit (16 MiB for the serial log, 4 MiB for the QEMU log) moves to `NAME.1`, replacing the one there, so a boot keeps at most twice that, its latest; a QEMU log that was moved aside starts with a line saying so. |
| `consoles/` | The console, `console.sock`, unless consoles live elsewhere (see [Serial ports](#serial-ports)). |
| `status.json` | The runner's last published status, which `ogvm show` reads. The runner also keeps a copy in the container's memory, in `/dev/shm`, which `ogvm show` in the container reads instead when it is newer: while the disk is full, `status.json` can't be updated. After a crash of the host, `status.json` can be out of date or, rarely, empty until the next `ogvm run`. (With `docker run --ipc=host`, that is the host's `/dev/shm`, where a copy, `ogvm-status-*.json`, can outlive its container.) |
| `tmp/`, `lock` | Runtime files, and the lock that one `ogvm run` holds. A CM8100's unpacked initramfs stays in `tmp/`: a boot by the same ogvm uses it again if its SHA256, and that of the signed kernel it came from, are still those recorded with it. |

ogvm prepares a VM only in an empty directory, staging its work inside it and writing
`vm.json` last. If preparation is interrupted, the next `ogvm run` cleans up its own
files and starts again; a directory holding anything else is refused. Until a new VM's
first login prompt, or until its [first-boot setup](#first-boot) finishes, ogvm keeps a
fresh disk in `tmp/first-boot/`, with the setup stick and, for a clone, a matching TPM
state, to start over if interrupted.

## Waiting for a VM

`status.json`, in the VM directory, is the runner's status snapshot. Tests and pipelines
can wait on it rather than on ogvm's log messages, which are for people and may change.
`ogvm show --json` prints it. For example, to check for the web GUI's listener:

```sh
docker exec og1 ogvm show --json | jq -se 'any(.state == "running" and .access.https == 443)'
```

Keep `-s` and `any` in conditions of your own: in the first moments, ogvm has no status
yet, and jq 1.6 with `-e` alone takes the empty answer for a yes.

A waiter also checks that it is the run it waits for and that the snapshot is fresh, as below.
The runner replaces it atomically whenever something in it changes. While the disk that
holds the VM is full, `status.json` goes stale, but `ogvm show --json` in the container
prints the runner's copy of it, which stays fresh. Within its `status_version` (1), fields
are only ever added, never changed or removed. Fields that don't apply yet are left out, so
test them with defaults, as with `jq`'s `//`.

| Field | |
|---|---|
| `status_version` | 1. |
| `run_id` | Identifies the `ogvm run` that wrote it. A restarted container has a new one, so wait for a different `run_id` before reading the rest. |
| `state` | `preparing`, `starting` (QEMU is being started; between boots too), `running` (the guest has been started), or, once the run is over, `stopped` or `failed` (with `error`). |
| `paused` | Since when and why QEMU has paused the Opengear: the disk that holds the VM is full. In the rare case that QEMU doesn't answer ogvm's question why, it says that instead. `state` stays `running`, and `access` and `login` are left out until the Opengear goes on, which ogvm lets it do within about a minute once 1 GiB is free on that disk. |
| `updated`, `heartbeat_seconds` | While the runner runs, it rewrites the snapshot at least every `heartbeat_seconds` (10). A snapshot in a non-final state that is much older than that, say three heartbeats, is stale: its runner is gone or stuck, or, if `ogvm show --json` in the container prints a fresh one, the disk that holds the VM is full. Within the runner's PID namespace, `pid`, `pid_start`, `boot_id` and `pid_namespace` identify the runner for an exact check; `ogvm show` makes it. |
| `boots` | The QEMU launches of this run: it goes up at each guest reboot. |
| `qemu` | The QEMU build of this run. |
| `slot`, `firmware_version`, `other_slot` | The boot slot and firmware of the last boot, and the other slot as it found it. |
| `fallback_to_new` | The Opengear once fell back to a slot that had not booted since it was installed. This stays true on later starts and after upgrades. `provisioning_state` describes the VM's original setup, not necessarily its current settings. |
| `provisioning_state` | First-boot setup: `pending`, `in_progress`, `complete`, `opted_out` (nothing to set up), or `failed` (`provisioning` says why). On later boots, `complete` doesn't mean the Opengear is ready yet. Give up on `failed`, on a final `state`, or on a stale snapshot. |
| `startup_config_partial` | An older ogvm was interrupted during import, so the guest may hold only part of the startup config. |
| `wiring` | `followed` (links are followed as they come and go) or `lost` (the links are no longer followed, so their states are as last seen). Older snapshots may say `fixed` (links set for the whole run). |
| `ports` | Each network port: `name`; `linked` (it has the private network, or the interface named after it is there, wired to the VM, and its peer is up); `present`, `wired` and `mtu` for that interface; `held` (its carrier waits for provisioning, for the private link or to replace the factory address); and `carrier`, the carrier the guest was last given. `carrier` says nothing about a service in the guest being reachable. |
| `access` | For [web GUI and SSH](#web-gui-and-ssh) forwarding: `via` (the Opengear port), `https` and `ssh` (the container port numbers, each omitted if it couldn't be opened), `user` and, only for the factory password, `initial_password`. `usb_manifest` is true if you supplied [your own manifest](#your-own-usb-stick). These are the listeners, not a check of the guest's services or your script. |
| `login` | How to sign in, once this boot has reached the console login prompt and ogvm's own setup has finished. After a setup failure, ogvm offers only the console. If the console login is disabled, check the service you want instead. |
| `console`, `serial_ports`, `connected_ports`, `unreachable_ports` | The console socket, the serial ports' directory (none for empty jacks), the serial ports that have a client, and those of them that, while a QEMU is attached, have no connection to the guest (ogvm keeps trying). |

`provisioning`, `boot_note` and each port's `link` describe the same things for people.
`ogvm show` prints them, and their wording may change.

## The console

`ogvm run` is the only reader of the VM's console. It records every boot in `logs/` and
serves one client at a time on `console.sock`; another client is told the console is
busy. A client stays attached across guest reboots. During ogvm's USB setup or while making a
golden image, a client sees the output but its input is discarded. ogvm watches for
the setup result and login prompt; it never types on the console.

`ogvm console` is a plain socket client; `socat -,raw,echo=0 UNIX-CONNECT:console.sock`
works too.

## Serial ports

Each serial port listens on its own socket beside the console: `port01.sock` to
`port48.sock`. Connecting to one plugs a cable into that port, and the Opengear sees
carrier (DCD, with DSR and CTS) on it exactly while the connection lasts; carrier means
"cable connected", not "device healthy", as on hardware. The Opengear has no cabling
configuration of its own: to cable a port to a device's console, connect the two sockets,
with a patch panel such as [console-xconnect](https://github.com/philsphicas/console-xconnect)
or by hand with `socat UNIX-CONNECT:port01.sock UNIX-CONNECT:/path/to/device.sock`.

- A port takes one client at a time; another is disconnected at once, without a message
  (anything written would reach the device at the other end of the cable).
- `ogvm run` owns the sockets, so a cable stays plugged in across guest reboots. While the
  guest isn't running, input is discarded.
- There's no flow control: up to 1 MiB waits for a side that isn't taking data, and
  beyond that it's dropped, so one side never holds up the other.
- The ports listen with `/consoles` mounted or `OGVM_CONSOLES` set. Without either,
  they are empty jacks. Mount the lab's consoles directory, or this node's own directory in it:
  mounting only another node's leaves this node's sockets inside the container.
- If a port with a client can't reach the guest's side, for example if the connection to
  QEMU fails, it keeps trying, backing off up to five seconds, for as long as that
  client stays and that QEMU runs.
- `ogvm show` lists the ports that have a client, and, while a QEMU is attached, marks
  any that has a client but no connection to the guest. The console can be cabled too, for
  example to another Opengear's port; `ogvm console` then reports it as in use.

Every container that mounts a lab's consoles directory is trusted: each can already
connect to, or tamper with, any socket there. ogvm's sockets have mode 0660, which keeps
out other users on the host only if the directories they are in can be written by UID 1000
alone, and the socket's group (1000, or a setgid directory's) has only the lab's users in
it. ogvm creates or takes over a console directory that way, but leaves one that already
belongs to 1000 as it is.

## CM8100

The CM8100 models run on QEMU's `virt` machine under emulation (TCG), so they need no
`/dev/kvm`. We timed a CM8148-10G with firmware 26.11.1 and the default 2 vCPUs on four
CPUs of an x86-64 WSL 2 host. Each time, a second VM started alongside it on four other
CPUs. From container start with an empty VM directory, it took on average 3 minutes
22 seconds to reach the login prompt and 3 minutes 47 seconds to finish provisioning.
On a restart the login prompt came after 57 seconds. In a separate test on a quiet host,
a new VM starting alone reached the login prompt after 157 seconds. Allow more time on
a busy host. Give the container at least as many CPUs as the guest.

If the host has at least four CPUs to spare, `OGVM_CPUS=4` can make a restart faster.
In an earlier test with 0.3.1, the login prompt came about 8 seconds sooner. Commands
in the guest didn't get faster, and the restart used about 16% more CPU time in total.

Leave the host CPU to spare. The firmware's connection manager gives its actions a time
limit, which a guest starved of CPU (several CM8100s booting at once, say) can exceed: it
then logs `timeout for action carrier-up` and, for example, never installs a port's
static gateway. The port's carrier going down and up again (its link's peer going down and
up) makes it try again.

The firmware's own kernel supports only the hardware's SoC, which QEMU doesn't model. So
each boot checks the slot's signed kernel, as the hardware's boot loader does, takes its
release and the initramfs built into it, and boots the ogvm kernel for that release
(upstream Linux at the same version, from
[ogvm-kernels](https://github.com/philsphicas/ogvm-kernels)) with that initramfs. The
firmware's root file system and early boot are unchanged. Each boot uses this ogvm's
kernel for the release, whichever kernel the VM booted for it before (nothing it boots
measures the kernel), and `vm.json` records it; if the VM boots a release this ogvm has no
kernel for, such as after an upgrade to newer firmware, ogvm stops with an error naming
it. A device tree presents the machine as the hardware: the ports where the firmware
expects them, the serial cards' buses, the unit's model and serial number, and the
firmware's signing certificate.

The ogvm kernel has the drivers built in. ogvm prevents it from loading the firmware's
modules and from running `modprobe` on demand. Otherwise the kernel can run `modprobe`
thousands of times during first-boot configuration, enough to make it time out.
As on a CM8148, a program has 3,056 MiB of address space and the kernel randomizes its
memory map.

The disk is that of a physical CM8148: 29.18 GiB, with the same partitions, and 25 GiB
of it for `/mnt/nvram`, where the Opengear keeps its logs and its Docker containers and
images. On the host, it takes only what the Opengear has written, about 2 GiB after the
first setup. ogvm 0.4.0 and older refuse a VM with this disk, which still runs with this
version afterwards. A VM or golden image created by ogvm 0.4.0 or older, and a clone of
such a golden image, keeps the disk it was created with: 8 GiB, with about 3.9 GiB for
`/mnt/nvram`. ogvm never resizes a disk, and `ogvm show` gives its size. For the larger
disk, create a new VM; it can take over the old one's configuration from `ogcli export`
as its [startup config](#startup-config).

Differences from the hardware:

- The CPU is a Cortex-A15, not the CM8148's Cortex-A9. In `/proc/cpuinfo`, programs see
  part `0xc0f`, revision 0, rather than `0xc09`, revision 1, and two extra features,
  `lpae` and `evtstrm`. As on the Cortex-A9, the integer divide instructions (`SDIV`
  and `UDIV`) and VFPv4 are absent. An ARM program you installed yourself that uses
  them stops with `Illegal instruction`, even if it ran on ogvm 0.4.0.
- The switch isn't emulated: `net1` and `net2` are separate ports, and the switch's
  internal uplink (`sw0`) leads nowhere.
- The USB console ports and cellular modems aren't emulated.

## Firmware upgrades

Upgrade the Opengear as you would the hardware: from its web UI or REST API, or with
`puginstall URL` in its shell. The VM reaches only what its ports are linked to, so the
bundle's URL must be reachable through one of them. In an isolated lab, serve it from a
Linux node on one of the Opengear's ports, as in
[`examples/containerlab/upgrade.clab.yml`](examples/containerlab/upgrade.clab.yml).

ogvm takes no part in the upgrade itself. The firmware installs the bundle into its
other boot slot (`platypus_0` or `platypus_1`) and puts that slot first in its boot
order. When the guest reboots, ogvm starts QEMU again and, as the firmware's boot
loader does, boots the first slot in the boot order that can boot, after checking its
signed kernel and command line against the pinned signer. The firmware marks the new
slot booted once it is up: its `rauc-mark-good` service runs when boot completes, just
before the console shows its login prompt. If the slot's first boot ends before that, the
next boot falls back to the other slot, as on hardware. The guest can answer SSH earlier:
about 20 s earlier on an OM2248-10G upgraded from 25.11.9 to 26.11.1, and minutes
earlier on a CM8100.

On a new VM, until one of its slots has booted, a guest reboot before the
firmware marks its slot booted (such as the firmware restarting a slow first boot after a
timeout) is no sign against the firmware, whose signature ogvm checked when it prepared
the VM. That slot keeps its trial, and the next boot tries it again, unless the firmware
marked the slot bad or changed the boot order.

Once first-boot setup succeeds, or the first login prompt appears on a VM without
setup, an unexplained restart stops ogvm with an error if only the kernel has printed
messages so far and the Opengear has written nothing to its disk. If only `platypus_0`
has booted, `platypus_1` is untried, both still have the original firmware version and
the boot order and marks haven't changed, the next start tries `platypus_0` again. Even
if this keeps happening, ogvm never switches to the factory system just for that. A
restart later in the boot counts as a failed boot, as on the hardware, and an upgrade's
first boot still falls back as before.

ogvm doesn't retry on its own. A container restart policy can keep trying, with
the same error each time. If so, stop the container and check that the VM's
settings and TPM state (`tpm/` in [the VM directory](#the-vm-directory)) still
match its disk. If you can't restore them, restore a backup of the whole VM
directory or create a new VM.

`ogvm show` reports which slot and firmware the last boot used, and the other slot:

```
Boot          platypus_1, firmware 25.11.9 (boot 2 of this run): a trial: the slot had not been marked booted since it was installed
Other slot    platypus_0, firmware 22.11.0; as boot 2 found it, it has booted
```

A boot that falls back says so in `ogvm show` and the log, for example
`falling back: platypus_1 (firmware 25.11.9), first in the boot order, did not finish
its last boot`. So an Opengear back at its login prompt after an upgrade hasn't
necessarily upgraded: check the slot and firmware. If the slot it falls back to hadn't
booted since it was installed, `ogvm show` warns that the original settings and root
password may not apply. That warning stays even after the slot boots successfully
or you upgrade. If the password is still the factory one, use `default`.
`Created` still names the bundle the VM was created from, and `OGVM_FIRMWARE`, if
set, must still name that bundle.

On a CM8100, the new slot's kernel release needs an ogvm kernel in this ogvm (see
[CM8100](#cm8100)). A CM8148-10G upgraded from 25.11.9 to 26.08.2 and then to 26.11.1,
each in turn into the other slot, with ogvm booting its kernel for each new kernel release
as the new slot first booted. The firmware refuses to install the version it runs again,
unless told to ignore the version (`puginstall -I URL`). Reinstalling 26.11.0 that way on a
CM8148-10G switched slots as an upgrade does, and the new slot booted and stayed.

**Stopping the container during an upgrade.** This was tested from 22.11.0 to 25.11.9
on an OM2248-10G, starting the container again with the same `/data` each time:

| Stopped | When the container starts again |
|---|---|
| while the bundle downloads | The old slot boots. Start the upgrade again. |
| while the bundle installs, with `docker stop` or `docker kill` | The old slot boots: the firmware marks the slot it installs into bad until the install completes. Start the upgrade again. |
| during the new slot's first boot, before the firmware marks it booted | The old slot boots, as after a power cut on hardware: the firmware falls back. Upgrade again. |
| once the new slot is up | The new slot boots. |

Stopping the container during an ordinary boot doesn't make the next boot fall back:
ogvm undoes the boot attempt, and the same slot boots next time. The new slot's first boot is
the exception: it migrates the configuration from the old slot, and the firmware can't
resume a migration that was cut short. Booting that slot again lost configuration in
testing, including the firewall's services, which made SSH unreachable.

## Golden images

A golden image is a VM in its factory state, kept to start other VMs from: its first boot
ran to the login prompt, with nothing provisioned, and it was powered off cleanly. A
clone of it skips that first boot. In testing with ogvm 0.2.0, a clone of an OM2248-10G
reached its login prompt in about 30 seconds instead of about 2.5 minutes. With 0.3.0, a clone
of a CM8148-10G (emulated) reached it in about a minute, and its first setup was complete after
about 2 minutes instead of a little over 3. Making that golden image took about 3 minutes.

**Making one.** Run ogvm on an empty directory with `OGVM_GOLDEN_MAKE=1`, a firmware
bundle (see [Firmware](#firmware)), and the model, CPUs and memory its clones start with.
It boots the VM once and powers it
off at its first login prompt. By then the firmware has marked its slot booted and done its
first-boot work. ogvm then records the SHA256 of the disk and TPM state in `vm.json` and
exits 0:

```sh
docker run --rm --device /dev/kvm -v "$PWD/golden:/data" -v "$PWD/firmware.raucb:/firmware.raucb:ro" \
  -e OGVM_GOLDEN_MAKE=1 -e OGVM_MODEL=OM2248-10G -e OGVM_MEMORY=2048 \
  ghcr.io/philsphicas/ogvm:VERSION
```

It provisions nothing, so it refuses `OGVM_ROOT_PASSWORD` (other than empty),
`OGVM_HOSTNAME`, static addresses and `OGVM_STARTUP_CONFIG`: they are the clones'.
If it is interrupted while preparing the VM, the next run starts over, as for any VM;
once the VM has started, an interrupted or failed making leaves a directory that ogvm
refuses: remove it and make the golden image again. A golden image never runs again (`ogvm run` refuses it), and
`ogvm show` reports it. It takes about 1.8 GiB (OM2200) or 1.3 GiB (CM8100) of disk.

**Cloning it.** Mount the golden image's directory read-only and set `OGVM_GOLDEN` to it
when creating a VM. In containerlab, every clone binds the same directory:

```yaml
og1:
  kind: linux
  image: ghcr.io/philsphicas/ogvm:VERSION
  restart-policy: "no"
  devices: [/dev/kvm, /dev/net/tun]
  cap-add: [NET_ADMIN]
  env:
    OGVM_GOLDEN: /golden
  binds:
    - golden:/golden:ro
```

The clone's disk is a qcow2 overlay whose backing file is the golden image's disk, and
its TPM state is a copy. So the golden image must stay at the same path in the container,
unchanged, for as long as its clones exist. ogvm checks the golden image's SHA256s when it
creates a clone, and its size and modification time each time a clone starts. Each running
clone holds the golden image's lock shared. A clone stores only what it writes: about
15 MiB per boot on an OM2200, and 500 to 800 MiB on a CM8100 by the end of its first
setup. An upgrade writes the new slot into the clone's own disk, too.

A clone has the golden image's model, firmware and BIOS: `OGVM_MODEL` and `OGVM_FIRMWARE`
may be unset or repeat them. It starts with the golden image's CPUs and memory, which
`OGVM_CPUS` and `OGVM_MEMORY` change, when it is created or on any run, as for any VM (see
[Configuration](#configuration)), unless it is on the legacy OM2200 BIOS, whose clones keep
them. This ogvm's asset store must have the golden image's BIOS, and this ogvm a kernel for
each CM8100 kernel release the golden image booted; a clone runs on this ogvm's QEMU and
kernels.

**In an image.** A golden image can also go into an image of its own, whose containers
then start as clones of it, with no mount and no firmware bundle (ogvm reads the golden
image as UID 1000):

```dockerfile
FROM ghcr.io/philsphicas/ogvm:VERSION
COPY --chown=1000:1000 golden /golden
ENV OGVM_GOLDEN=/golden
```

In an earlier test, its containers reached the login prompt after 47 seconds (OM2248-10G)
and 51 seconds (CM8148-10G).

A clone kept in a volume or folder (see [Keeping a VM](#keeping-a-vm)) runs only in images
that hold the same golden image at the same path: one built again from the same `golden`
folder does, since `COPY` keeps the files' modification times. The golden image holds the
installed firmware, so never push such an image to a public registry.

**What clones share.** Each clone has its own instance ID, so its own MAC addresses and
serial number. Even if you supply no settings, the first boot makes the clone its own
SSH certificate authority and host keys, HTTPS certificate and machine ID before applying
any [first-boot settings](#first-boot).
sshd and the web server use the new keys and certificate at once; services already running
keep the golden image's machine ID until the clone next boots.

An existing clone made with `OGVM_ROOT_PASSWORD=` on 0.3.2 started with the
golden image's keys, certificate and machine ID. Upgrading doesn't replace them.
To give it its own, make a new clone.

Clones share:

- Legacy BIOS: for an OM2200 golden image on the legacy BIOS (see
  [The OM2200 BIOS](#the-om2200-bios)), its serial number, CPUs and memory. The firmware
  sealed its disk keys against SMBIOS tables that hold them, so a clone with others could
  not unseal them. The normalized BIOS leaves them out of its measurements, and a CM8100
  has none.
- The software TPM's identity, such as its endorsement key, since its state is copied.
- root's own SSH key pair, `~/.ssh/id_rsa`. Before you let a clone's root sign in to other
  machines with a key, run `ssh-keygen -t ed25519` on the clone, and add
  `~/.ssh/id_ed25519.pub` to their `authorized_keys`. No other clone has this key, and the
  firmware doesn't replace it. If they already have a clone's `id_rsa.pub` there, remove
  it: every clone of the image can sign in with it.
- Anything else the firmware made on its first boot and does not make again.

## In the container

The image runs `tini` as PID 1 and `ogvm run` under it. `ogvm run` starts as root to
give `/data` (and a console directory under a mounted `/consoles`) to UID 1000 and to find
the group that owns `/dev/kvm`; it then runs the VM, QEMU and the software TPM as
1000:1000 with that group, without capabilities or a way to gain any. The root process
stays only to pass signals on and to wire the container's network links (see
[Links in the container](#links-in-the-container)). An empty `/data`
owned by another user is given to 1000 at mode 0755; a non-empty one must already belong
to 1000 and is left as it is. A console directory outside `/data` (`/consoles/NODE`, or
`OGVM_CONSOLES`) that doesn't already belong to 1000 is given to 1000:1000 at mode 0755,
so point it at a directory used only for that; one that does is left as it is. The
sockets in it have mode 0660: root and members of group 1000 can connect, or of the
directory's group if it is setgid.

Reboots of the Opengear happen inside the container. When the Opengear powers off, the
container ends with exit status 0. `docker stop` gives QEMU a few seconds to exit cleanly,
but doesn't shut the Opengear down first: to the Opengear, it is like a power cut.

Started with `docker run --user` and a user other than root, `ogvm run` runs as that user
from the start, so nothing is done as root: that user needs a `/data` it can write (the
image's belongs to 1000) and, for an OM2200, access to `/dev/kvm`, typically with
`--group-add` and the GID that owns `/dev/kvm` on the host (`stat -c %g /dev/kvm`).

The image is based on Azure Linux 3.0, with ogvm built by Microsoft Go; both are pinned by
digest, and the `GO_IMAGE` and `BASE_IMAGE` build arguments of
[`container/Dockerfile`](container/Dockerfile) replace them.

The image holds ogvm's QEMU (from [ogvm-qemu](https://github.com/philsphicas/ogvm-qemu)),
the OM2200 BIOSes (from [seabios-vpd](https://github.com/philsphicas/seabios-vpd)) and the
CM8100 ogvm kernels (from [ogvm-kernels](https://github.com/philsphicas/ogvm-kernels)), one
for each release of the firmware's own kernel, in `/usr/share/ogvm`, a read-only asset store
that ogvm checks against the SHA256s pinned in
[`internal/assets/assets.txt`](internal/assets/assets.txt) before each run. Every VM runs
on the image's QEMU for its platform and, on a CM8100, boots the image's kernel for its
firmware kernel's release, whatever it used before. The machine types (`pc-q35-8.2`,
`virt-8.2,highmem=off`) stay the same, but the CPU features can change. `OGVM_ASSETS`
selects a store, not a QEMU build: it must have the image's build for the VM's platform
and, on a CM8100, the kernel for the firmware release. When you change ogvm versions,
update the store with `sh container/fetch-assets.sh DIR` from the new source or unset
`OGVM_ASSETS` to use the image's store.
An OM2200 keeps the BIOS it was created with (see [The OM2200 BIOS](#the-om2200-bios)).
`vm.json` records the QEMU build and kernels the VM last used, which `ogvm show` names; a
boot on another QEMU build or kernel logs it.

In `assets.txt`, each platform names its QEMU build. Both platforms use the same build, which
the image holds once; if they named different builds, the image would hold both.

### The OM2200 BIOS

The firmware seals its disk keys to the TPM against PCRs that include SeaBIOS's measurement
of the SMBIOS tables (PCR1). New OM2200 VMs use seabios-vpd v0.2.0's normalized SMBIOS
build, `bios-vpd-normalized-smbios.bin`, which measures the tables without the system
UUID and serial number and without the CPU and memory structures; the SKU and the BIOS's
own version are still measured. Another BIOS version or build variant can change PCR1, by
what it puts in the tables or measures of them, so a VM keeps the BIOS it was created with;
`ogvm show` names it. What QEMU puts in the tables comes from ogvm's settings and the
machine type, `pc-q35-8.2`, and SeaBIOS measures nothing else QEMU supplies into the PCRs
the disk keys are sealed against, so as far as the BIOS goes, a VM can run on another QEMU
build. The firmware itself also extends PCR15, from inputs ogvm doesn't know. So before a
VM's first boot on another build, back up its directory (see
[The VM directory](#the-vm-directory)): a boot that cannot unseal the disk keys can use up
its [slot's trial](#firmware-upgrades). Its CPUs and memory can change on each run (see
[Configuration](#configuration)), and a clone of a golden image on it has its own serial
number (see [Golden images](#golden-images)).

**Legacy BIOS.** OM2200 VMs created before ogvm adopted the normalized build (by ogvm
v0.1.0, or a later build until then) use v0.1.0's `bios-vpd.bin`, which measures the
tables whole, and keep it: the image holds it for them. Their firmware sealed their disk
keys against their serial number, CPUs and memory, so those are fixed at creation. This is
compatibility, to be removed once no such VMs are left.

### The OM2200's clock

The firmware's kernel doesn't know that it runs in a VM. By itself, it may find the CPU's
time stamp counter (TSC) unreliable, or fail to measure its speed. Then it tells the time by
QEMU's HPET, which takes far longer to read and slows down everything the Opengear does. If
the VM also gets too little CPU, its boot can stall, or even hang for good.

So with firmware 25.11.9, 26.08.2 and 26.11.1, ogvm adds two kernel options: `tsc=reliable`
has the kernel trust the TSC, and `tsc_early_khz` gives it the speed, which KVM knows. ogvm
does so only if

- the host uses the TSC for its own clock, too: its file
  `/sys/devices/system/clocksource/clocksource0/current_clocksource` says `tsc` or, as in
  WSL 2, `hyperv_clocksource_tsc_page`;
- the host has Linux 5.16 or later, so that the TSC can stand still while a full disk pauses
  the Opengear.

If not, ogvm's log says why, and the kernel chooses its clock by itself. The same file in the
Opengear's shell names its clock: `tsc` or `tsc-early`, or `hpet`.

With the options, the kernel no longer notices if the TSC is wrong. If the host is a VM and
moves to hardware whose TSC has another speed, the clocks of its Opengears can run too fast
or too slow, also after their next start. Restarting the host corrects that.

With every firmware version, ogvm also adds `no_timer_check`. By itself, the kernel waits for
a few ticks of its timer early in each boot, and panics if they come too late, as they can on
a busy host. It does so to find a timer that is wired wrongly. The VM's isn't, and Linux
leaves this check out if it knows that it runs under KVM.

## In containerlab

An Opengear is a `linux` node. Its consoles go in the lab's `consoles` directory, shared
with the patch panel and the devices, so each lab has its own and labs with the same
node names can run side by side:

```
clab-LAB/consoles/og1/console.sock    the Opengear's console
clab-LAB/consoles/og1/port01.sock …   its serial ports
clab-LAB/consoles/ceos1/console.sock  a device's console
```

```yaml
og1:
  kind: linux
  image: ghcr.io/philsphicas/ogvm:VERSION
  restart-policy: "no"          # kind linux would restart an Opengear powered off
  devices: [/dev/kvm, /dev/net/tun]   # /dev/kvm: OM2200 only; /dev/net/tun and NET_ADMIN: network links
  cap-add: [NET_ADMIN]
  env:
    OGVM_MODEL: OM2248-10G
  binds:
    - __clabDir__/consoles:/consoles
    - firmware.raucb:/firmware.raucb:ro
xc:
  kind: linux
  image: ghcr.io/philsphicas/console-xconnect:1.0.0
  network-mode: none
  restart-policy: "no"
  binds:
    - __clabDir__/consoles:/consoles
  env:
    XC_CABLES: |
      og1/port01 ceos1/console
```

The node name (`og1`) names its console directory. Set `OGVM_HOSTNAME` if you want the
Opengear to use it as its hostname too. Set
`OGVM_MODEL` in a lab, whose links name the model's ports anyway: without it, ogvm learns
the ports only from the bundle, a few seconds into preparing the VM, and until then the
container's own network stack may send a few packets on its links, such as IPv6 router
solicitations.
containerlab checks that bind sources exist, so create the lab's `consoles` directory, next
to the topology file, before the first deploy: `mkdir -p clab-LAB/consoles`. To recable,
edit `XC_CABLES` and deploy again: containerlab recreates the panel, which unplugs and
replugs its cables.

Each Opengear is kept in its container, so `containerlab destroy` deletes it, and the next
deploy creates and provisions a new one. To keep it, bind a folder of the node's at `/data`
(`- __clabNodeDir__/data:/data`) and create that before the first deploy too
(`mkdir -p clab-LAB/og1/data`); `containerlab destroy --cleanup` deletes it, VM and all.
See [Keeping a VM](#keeping-a-vm).

[`examples/containerlab/serial.clab.yml`](examples/containerlab/serial.clab.yml) is a
complete lab: two Opengears and a cEOS switch with a console socket from
[ceos-serial-console](https://github.com/philsphicas/ceos-serial-console). Its first lines
list what to put next to it, and the directory to create:

```sh
cd examples/containerlab
mkdir -p clab-serial/consoles/ceos1
containerlab deploy -t serial.clab.yml
```

## Development

On Linux, `make build assets` builds `build/ogvm` and installs the assets in
`~/.cache/ogvm`. For debugging, with the image's tools installed, you can run
`build/ogvm run DIR` as an ordinary user. Only the image opens ports 443 and 22.

`make test` runs `go vet` and the tests, `make lint` runs golangci-lint. The test of the
container's link plumbing (TAPs, `tc` redirects, link events) runs only as root, in a
network namespace of its own; CI runs it with `sudo`.

CI builds [small test bundles](test/firmware) from source and boots a CM8148-10G
and an OM2248-10G in the image it just built. It checks first-boot provisioning,
all 48 serial ports by loopback, a restart with the same VM and an upgrade.
On both models it checks carrier and ping as links come and go and after a
guest reboot. In containers that cannot wire links it checks forwarding through
Docker's published ports 443 and 22, using TCP echo rather than HTTPS or SSH. On the
CM8148-10G the upgrade must switch to the ogvm kernel for the new release. It checks
the CPU features, address space and address randomization before and after the upgrade.
On the OM2248-10G it also checks interruptions during download, install and first
boot, and fallback to the old slot. It makes a golden image, starts two clones with
their own identities and upgrades one without changing the other or the golden image.
It checks that a refused startup config is reported without its password hashes and
an interrupted setup starts over on a fresh disk.

Only the `ogvm` executable is replaced, with one that trusts this run's signer
and recognizes the test platforms. The normal image must refuse the bundles and
the VMs they made. Neither the bundles nor the test executable are published.

**Before every release, run the tests below with real firmware.** The test guests
exercise ogvm, not the hardware firmware's boot, disk encryption, services or command
output. They cannot show what a change in that firmware breaks. The real-firmware tests
run only on your machine, with bundles you supply.

[`test/e2e/access.sh`](test/e2e/access.sh) mounts the bundle, lets ogvm pick the
model and publishes ports 443 and 22 on localhost. It checks that neither port
is open during provisioning and that the web GUI and SSH
answer afterwards and again after a guest reboot. It needs Docker, `jq`, `curl`,
`ssh` and `sshpass`, and `/dev/kvm` for an OM2200:

```sh
make image
IMAGE=ogvm:dev OGVM_FIRMWARE=/path/to/OM22xx-25.11.9-production-signed.raucb test/e2e/access.sh
IMAGE=ogvm:dev OGVM_FIRMWARE=/path/to/CM81xx-26.11.1-production-signed.raucb test/e2e/access.sh
```

[`test/e2e/network.sh`](test/e2e/network.sh) runs an OM2248-10G in containerlab with Linux
peers and checks static addresses, ping, SSH and LLDP through its links, a link added after
boot, a peer going down and up, and a link removed and added again:

```sh
IMAGE=ogvm:dev OGVM_FIRMWARE=/path/to/OM22xx-25.11.9-production-signed.raucb test/e2e/network.sh
```

[`test/e2e/cm8100.sh`](test/e2e/cm8100.sh) runs a CM8148-10G the same way, with Linux
peers on `net1`, `net2` and `net3` and serial port 1 cabled through console-xconnect to a
peer's console. It checks first-boot provisioning (including one interrupted by a killed
container), the switch ports with `ogcli`, the serial port's carrier and data both ways,
the console, a guest reboot, and a restarted and a recreated container keeping the VM's
identity:

```sh
IMAGE=ogvm:dev OGVM_FIRMWARE=/path/to/CM81xx-26.11.1-production-signed.raucb test/e2e/cm8100.sh
```

[`test/e2e/startup-config.sh`](test/e2e/startup-config.sh) applies
[`examples/containerlab/startup-config.cfg`](examples/containerlab/startup-config.cfg) to an
OM2248-10G (or, given a CM81xx bundle, a CM8148-10G) in containerlab. It kills the container
during setup and checks that the next boot applies the settings once on a fresh disk.
It checks the root password, added user, static address and LLDP over SSH, then verifies
that a restarted container, and one recreated with a changed config, do not apply it
again. A refused config is reported without the password hash in it; only a new VM takes
the corrected file:

```sh
IMAGE=ogvm:dev OGVM_FIRMWARE=/path/to/OM22xx-25.11.9-production-signed.raucb test/e2e/startup-config.sh
```

[`test/e2e/upgrade.sh`](test/e2e/upgrade.sh) creates an OM2248-10G from an older bundle
and upgrades it with `puginstall` from a Linux node on `net3`. It checks the firmware
and slot the guest runs, and what `ogvm show` reports, after the upgrade, after another
reboot once the firmware has marked the new slot booted, and after the container restarts.
It also stops the container during the download, the install and the new slot's first
boot, kills it during the install, and checks that the VM boots again each time. Without
both bundles it skips:

```sh
IMAGE=ogvm:dev OGVM_FIRMWARE=/path/to/operations_manager-22.11.0-production-signed.raucb \
  OGVM_UPGRADE=/path/to/OM22xx-25.11.9-production-signed.raucb test/e2e/upgrade.sh [SCENARIO...]
```

[`test/e2e/golden.sh`](test/e2e/golden.sh) makes a golden image and runs two clones of it,
mounted read-only, on one Ethernet segment in containerlab. It checks that each clone has
its own SSH keys, HTTPS certificate, machine ID and MAC addresses, which the firmware's
services use, and its own serial number; that a clone runs with other CPUs than the golden
image's; that the clones reach each other; and that a clone keeps its identity across a
container restart and when its firmware rolls back an import. With `OGVM_UPGRADE`, one
clone also upgrades, and must keep its identity. Throughout, it checks that the golden
image is unchanged:

```sh
IMAGE=ogvm:dev OGVM_FIRMWARE=/path/to/bundle.raucb test/e2e/golden.sh
```

It tests an OM2248-10G; set `OGVM_MODEL=CM8148-10G` (with a CM8100 bundle) for a CM8100,
and `OGVM_UPGRADE=/path/to/newer.raucb` to upgrade a clone.

The tests bind-mount `OGVM_FIRMWARE`; with `IMAGE` set to a firmware image, it must be
that image's bundle.

## Releases

A release tag, `vX.Y.Z`, publishes a candidate: the image `ghcr.io/philsphicas/ogvm:X.Y.Z`
and a GitHub release, marked as a pre-release, with links to the source of the image's
assets, the image's reference by digest, the list of its OS packages as built, and
`SHA256SUMS` for both files. The image includes license notices in `/usr/share/doc/ogvm`.
`ogvm version` reports the version and the commit it was built from. `candidate` names
the newest release's image. The image is built for x86-64 only,
as its assets are. A version is published once: its release is never changed. The release notes
start with the version's section of [`CHANGELOG.md`](CHANGELOG.md); a tag `vX.Y.Z` without one
publishes nothing.

Once a candidate has passed the firmware tests, the Promote workflow, run by hand with the
candidate's image digest, moves `latest` and `X.Y` to that image and makes its release the
latest. Only a digest that a release tag published can be promoted; pre-release tags
(`vX.Y.Z-PRE`) are published but never become `candidate` or promoted. Pin images by
digest.

**Test images.** CI also publishes the image of `main`, as `main`, and that of each open pull
request from a branch of this repository (except Dependabot's), as `pr-NUMBER`, once the image
has passed its tests:

```sh
docker pull ghcr.io/philsphicas/ogvm:main        # or :pr-NUMBER
```

These images are public, as the releases are, but only for testing: the next push replaces
one, a pull request's is deleted after it is closed, and none is ever promoted. `ogvm version`
says what is in one: `main`, or the pull request and its newest commit, as in `pr-77-9856ae8`,
and the commit that was built, which for a pull request is GitHub's merge of it into its base
branch. A pull request can only use QEMU builds and kernels that are already released, since
the image build downloads them.

## License

MIT; see [LICENSE](LICENSE). The container image also contains QEMU, SeaBIOS, Linux kernels
and Azure Linux packages under their own licenses.
